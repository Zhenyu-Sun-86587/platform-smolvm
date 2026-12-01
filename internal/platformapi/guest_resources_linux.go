package platformapi

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
)

func (s *Server) guestResourceRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	s.guestFileV2Routes(mux, peer, verify)
	mux.HandleFunc("GET /v1/machines", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		return s.guestMachineList(w, r, peer, secret)
	}))
	mux.HandleFunc("POST /v1/machines/{machine}/tasks", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		target := r.PathValue("machine")
		caller, err := s.Auth.AuthenticateGuest(r.Context(), peer, secret, auth.GuestTask, target)
		if err != nil {
			return err
		}
		if err := s.checkGuestNetwork(r.Context(), peer, target); err != nil {
			return err
		}
		return s.acceptTask(w, r, auth.Principal{ID: caller.ID}, target, s.guestOperationAdmission(peer, secret, caller, 0))
	}))
	mux.HandleFunc("GET /v1/machines/{machine}/tasks", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		target := r.PathValue("machine")
		_, check, release, err := s.beginGuestResourceCall(r, peer, secret, verify, auth.GuestTask, target, 30*time.Second)
		if err != nil {
			return err
		}
		defer release()
		if err := check(r.Context()); err != nil {
			return err
		}
		return s.listMachineTasks(w, r, target)
	}))
	for _, suffix := range []string{"", "/output", "/cancel"} {
		method := http.MethodGet
		if suffix == "/cancel" {
			method = http.MethodPost
		}
		mux.HandleFunc(method+" /v1/tasks/{task}"+suffix, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
			return s.guestTask(w, r, peer, secret, verify, suffix)
		}))
	}
	for _, suffix := range []string{"", "/list"} {
		mux.HandleFunc("GET /v1/machines/{machine}/files"+suffix, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
			return s.guestReadFiles(w, r, peer, secret, verify, suffix == "/list")
		}))
	}
	mux.HandleFunc("PUT /v1/machines/{machine}/files", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		return s.guestUploadFile(w, r, peer, secret, verify)
	}))
}

func (s *Server) guestMachineList(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret string) error {
	var views []machineView
	ctx := r.Context()
	err := s.Auth.UseGuestGrant(ctx, peer, secret, auth.GuestList, "", func(tx *sql.Tx, caller auth.GuestPrincipal) error {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM machines WHERE deleted_at IS NULL AND (
			(? AND id=?) OR (? AND EXISTS (SELECT 1 FROM guest_created_machines c
			WHERE c.machine_id=machines.id AND c.creator_principal_id=? AND c.owner_principal_id=?))) ORDER BY id`,
			caller.Scope == auth.GuestScopeSelf || caller.Scope == auth.GuestScopeBoth, peer.MachineID,
			caller.Scope == auth.GuestScopeCreated || caller.Scope == auth.GuestScopeBoth, caller.ID, caller.OwnerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		views = []machineView{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			machine, err := s.DB.GetMachine(ctx, id)
			if err != nil {
				return err
			}
			view, err := s.viewMachine(ctx, machine, false)
			if err != nil {
				return err
			}
			views = append(views, view)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	return list(w, r, views, func(view machineView) string { return view.ID })
}

// Cross-machine Guest data access follows the registered private network.
func (s *Server) checkGuestNetwork(ctx context.Context, peer auth.AttestedGuestContext, target string) error {
	allowed, err := s.DB.GuestDataNetworkAllowed(ctx, peer.MachineID, target)
	if err != nil {
		return err
	}
	if !allowed {
		return auth.ErrForbidden
	}
	return nil
}

func (s *Server) beginGuestResourceCall(r *http.Request, peer auth.AttestedGuestContext, secret string, verify guestVerifier,
	action, target string, duration time.Duration) (auth.Principal, func(context.Context) error, func(), error) {
	ctx := r.Context()
	if _, err := s.Auth.AuthenticateGuest(ctx, peer, secret, action, target); err != nil {
		return auth.Principal{}, nil, nil, err
	}
	if err := s.checkGuestNetwork(ctx, peer, target); err != nil {
		return auth.Principal{}, nil, nil, err
	}
	caller, release, err := s.Auth.BeginGuestCall(ctx, peer, secret, action, target, duration, 0,
		func(tx *sql.Tx, guest auth.GuestPrincipal) error {
			return registry.AppendEvent(ctx, tx, "auth", target, "", map[string]string{"action": action, "grant_id": guest.GrantID}, true)
		})
	if err != nil {
		return auth.Principal{}, nil, nil, err
	}
	return auth.Principal{ID: caller.ID, CredentialID: caller.CredentialID}, s.guestResourceCheck(r, peer, secret, verify, caller), release, nil
}

func (s *Server) guestResourceCheck(r *http.Request, peer auth.AttestedGuestContext, secret string, verify guestVerifier,
	caller auth.GuestPrincipal) func(context.Context) error {
	return func(ctx context.Context) error {
		if _, err := verify(r.WithContext(ctx)); err != nil {
			return err
		}
		if err := s.Auth.CheckGuestGrant(ctx, peer, secret, caller); err != nil {
			return err
		}
		return s.checkGuestNetwork(ctx, peer, caller.Target)
	}
}

func (s *Server) guestTask(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret string, verify guestVerifier, suffix string) error {
	ctx := r.Context()
	if _, err := s.Auth.AuthenticateGuestCredential(ctx, peer, secret); err != nil {
		return err
	}
	id := r.PathValue("task")
	var target string
	var generation int64
	var raw []byte
	var revision sql.NullString
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT machine_id,binding_generation,result_json,environment_revision FROM tasks WHERE id=?", id).
		Scan(&target, &generation, &raw, &revision); err != nil {
		return err
	}
	if suffix == "/cancel" {
		caller, err := s.Auth.AuthenticateGuest(ctx, peer, secret, auth.GuestTask, target)
		if err != nil {
			return err
		}
		if err := s.checkGuestNetwork(ctx, peer, target); err != nil {
			return err
		}
		var body struct {
			Grace *int `json:"grace_seconds"`
		}
		if err := decode(r, &body); err != nil {
			return err
		}
		return s.accept(w, r, auth.Principal{ID: caller.ID}, tasks.Request{Method: "cancel", TaskID: id, GraceSeconds: body.Grace},
			registry.AcceptRequest{Kind: "task_cancel", MachineID: target, ExpectedGeneration: generation,
				AdmitGuest: s.guestOperationAdmission(peer, secret, caller, 0)})
	}
	caller, check, release, err := s.beginGuestResourceCall(r, peer, secret, verify, auth.GuestTask, target, 45*time.Second)
	if err != nil {
		return err
	}
	defer release()
	call, cancel := watchGuestAuthority(ctx, check)
	defer cancel(nil)
	if suffix == "/output" {
		machine, err := s.DB.GetMachine(ctx, target)
		if err != nil {
			return err
		}
		if binding := machine.CurrentBinding; binding != nil && binding.Generation == generation && binding.PowerState != registry.PowerRunning {
			_, release, err := s.AccessGuest(call, caller, target, check)
			if err != nil {
				return err
			}
			defer release()
		}
	}
	if err := check(call); err != nil {
		return err
	}
	page, err := s.machineTask(r.WithContext(call), id, target, generation, raw, revision.String, suffix, nil)
	if err != nil {
		return err
	}
	if err := check(call); err != nil {
		return err
	}
	return write(w, http.StatusOK, page)
}

func (s *Server) guestFileSession(ctx context.Context, binding registry.Binding, check func(context.Context) error, capability string) (*guestfiles.Session, error) {
	adapter, err := s.ForBinding(binding)
	if err != nil {
		return nil, err
	}
	return s.openNativeFilesWithAuthority(ctx, binding, adapter, capability, check)
}

func (s *Server) guestReadFiles(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret string, verify guestVerifier, directory bool) error {
	target := r.PathValue("machine")
	path, err := guestPath(r, directory)
	if err != nil {
		return err
	}
	caller, check, release, err := s.beginGuestResourceCall(r, peer, secret, verify, auth.GuestFiles, target, 5*time.Minute)
	if err != nil {
		return err
	}
	defer release()
	call, cancel := watchGuestAuthority(r.Context(), check)
	defer cancel(nil)
	binding, hold, err := s.AccessGuest(call, caller, target, check)
	if err != nil {
		return err
	}
	defer hold()
	capability := rt.FileReadCapability
	if directory {
		capability = rt.FileListCapability
		if r.URL.Query().Get("path") == "" {
			path = "/"
		}
	}
	session, err := s.guestFileSession(call, binding, check, capability)
	if err != nil {
		return err
	}
	defer session.Close()
	if directory {
		entries, err := session.List(path)
		if err != nil {
			return err
		}
		return list(w, r, entries, func(entry guestFileEntry) string { return entry.Name })
	}
	return downloadFileResponse(w, func(dst *fileResponse) error { return session.Download(path, dst) })
}

func (s *Server) guestUploadFile(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret string, verify guestVerifier) error {
	target := r.PathValue("machine")
	caller, err := s.Auth.AuthenticateGuest(r.Context(), peer, secret, auth.GuestFiles, target)
	if err != nil {
		return err
	}
	check := s.guestResourceCheck(r, peer, secret, verify, caller)
	if err := check(r.Context()); err != nil {
		return err
	}
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	call, cancel := watchGuestAuthority(r.Context(), check)
	defer cancel(nil)
	accessPrincipal := auth.Principal{ID: caller.ID, CredentialID: caller.CredentialID}
	return s.uploadFileWithAccess(w, r.WithContext(call), auth.Principal{ID: caller.ID},
		func(ctx context.Context) (registry.Binding, func(), error) {
			return s.AccessGuest(ctx, accessPrincipal, target, check)
		},
		func(ctx context.Context, binding registry.Binding, adapter rt.Adapter) (*guestfiles.Session, error) {
			return s.openNativeFilesWithAuthority(ctx, binding, adapter, rt.FileWriteCapability, check)
		},
		func(ctx context.Context, tx *sql.Tx) error {
			var err error
			release, err = s.Auth.ReserveGuestMutationCallTx(ctx, tx, peer, secret, caller, 5*time.Minute)
			return err
		})
}
