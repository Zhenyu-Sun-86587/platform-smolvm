package platformapi

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

const guestFileV2Duration = 5 * time.Minute

func (s *Server) guestFileV2Routes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	for _, endpoint := range fileV2Endpoints {
		mux.HandleFunc(endpoint.method+" "+fileV2Base+endpoint.suffix, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
			target := r.PathValue("machine")
			if endpoint.mutation || endpoint.suffix == "/capabilities" || endpoint.suffix == "/transfers/{transfer}" {
				return s.guestScopedFileV2(w, r, endpoint, peer, secret, verify, target)
			}
			principal, check, release, err := s.beginGuestResourceCall(r, peer, secret, verify, auth.GuestFiles, target, guestFileV2Duration)
			if err != nil {
				return err
			}
			defer release()
			call, cancel := watchGuestAuthority(r.Context(), check)
			defer cancel(nil)
			return s.serveFileV2(w, r.WithContext(call), endpoint, fileV2Authority{
				principal: principal,
				check:     check,
				access: func(ctx context.Context) (registry.Binding, func(), error) {
					return s.AccessGuest(ctx, principal, target, check)
				},
			})
		}))
	}
}

func (s *Server) guestScopedFileV2(w http.ResponseWriter, r *http.Request, endpoint fileV2Route,
	peer auth.AttestedGuestContext, secret string, verify guestVerifier, target string) error {
	caller, err := s.Auth.AuthenticateGuest(r.Context(), peer, secret, auth.GuestFiles, target)
	if err != nil {
		return err
	}
	check := s.guestResourceCheck(r, peer, secret, verify, caller)
	call, cancel := watchGuestAuthority(r.Context(), check)
	defer cancel(nil)
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	principal := auth.Principal{ID: caller.ID, CredentialID: caller.CredentialID}
	authority := fileV2Authority{
		// Guest credentials are rechecked through their proof and delegation
		// grant, not the APIToken/WebSession scope used by the mutation ledger.
		principal:  auth.Principal{ID: caller.ID},
		guestGrant: caller.GrantID,
		check:      check,
		access: func(ctx context.Context) (registry.Binding, func(), error) {
			return s.AccessGuest(ctx, principal, target, check)
		},
	}
	switch {
	case endpoint.mutation:
		authority.admit = func(ctx context.Context, tx *sql.Tx) error {
			allowed, err := registry.GuestDataNetworkAllowedTx(ctx, tx, peer.MachineID, target)
			if err != nil {
				return err
			}
			if !allowed {
				return auth.ErrForbidden
			}
			release, err = s.Auth.ReserveGuestMutationCallTx(ctx, tx, peer, secret, caller, guestFileV2Duration)
			return err
		}
	case endpoint.suffix == "/capabilities":
		// An unmetered probe can inspect a running Agent. It cannot wake a
		// machine or bypass the quota charged for real data operations.
		authority.access = func(ctx context.Context) (registry.Binding, func(), error) {
			machine, err := s.DB.GetMachine(ctx, target)
			if err != nil {
				return registry.Binding{}, nil, err
			}
			if machine.DeletedAt != nil || machine.CurrentBinding == nil {
				return registry.Binding{}, nil, registry.ErrNotFound
			}
			if machine.CurrentBinding.PowerState != registry.PowerRunning {
				return registry.Binding{}, nil, registry.ErrPowerState
			}
			return *machine.CurrentBinding, func() {}, nil
		}
	}
	return s.serveFileV2(w, r.WithContext(call), endpoint, authority)
}
