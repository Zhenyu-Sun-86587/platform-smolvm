package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/templates"
)

func (s *Server) computerViewerRequest(w http.ResponseWriter, r *http.Request, p auth.Principal, method string, width, height int, expected int64, app string) error {
	ctx := r.Context()
	session, err := s.desktopFor(ctx, r.PathValue("session"), p)
	if err != nil {
		return err
	}
	if session.Profile != templates.DesktopComputerUse {
		return &lifecycle.Failure{Code: "CAPABILITY_UNSUPPORTED", Message: "This desktop session has no managed Computer Use profile"}
	}
	unlock, err := s.lockLeaseDelivery(ctx, "computer:"+session.MachineID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.verifyDesktop(ctx, session.ID, p); err != nil {
		return err
	}
	binding, release, err := s.accessComputer(r, p, session.MachineID, &session)
	if err != nil {
		return err
	}
	defer release()
	if method == "launch" {
		profile, err := s.callDesktopGuest(ctx, binding, "display", struct{}{})
		if err != nil {
			return err
		}
		if profile.Error != nil {
			return desktopGuestError(profile.Error)
		}
		prepared, err := s.desktopLaunchEnvironment(ctx, binding, profile.EnvironmentLaunch)
		if err != nil {
			return err
		}
		reply, err := s.callDesktopGuest(ctx, binding, method, struct {
			ID          string              `json:"id"`
			Environment *desktopEnvironment `json:"environment,omitempty"`
		}{app, prepared})
		if err != nil {
			return err
		}
		if reply.Error != nil {
			return desktopGuestError(reply.Error)
		}
		if !desktopEnvironmentConfirmed(prepared, reply.EnvironmentRevision) {
			return &lifecycle.Failure{Code: "DESKTOP_COMMAND_UNCERTAIN", Message: "The desktop launch did not confirm its environment revision"}
		}
		result := map[string]any{"id": app}
		if prepared != nil {
			result["environment_revision"] = prepared.Revision
		}
		return write(w, http.StatusOK, result)
	}
	initial, err := s.callDesktopGuest(ctx, binding, "display", struct{}{})
	if err != nil {
		return err
	}
	if initial.Error != nil {
		return desktopGuestError(initial.Error)
	}
	display, viewer, err := s.publishComputerDisplay(ctx, binding, initial.Display)
	if err != nil {
		return err
	}
	if viewer != session.ID {
		return desktopEnded()
	}
	if expected != display.DisplayGeneration {
		return &lifecycle.Failure{Code: "DISPLAY_GENERATION_CHANGED", Message: "Read the current display before changing its dimensions"}
	}
	if display.Held || width == display.Width && height == display.Height {
		return write(w, http.StatusOK, display)
	}
	if err := s.verifyDesktop(ctx, session.ID, p); err != nil {
		return err
	}
	reply, err := s.callDesktopGuest(ctx, binding, method, struct {
		Expected guestDisplay `json:"expected"`
		Width    int          `json:"width"`
		Height   int          `json:"height"`
	}{initial.Display, width, height})
	if err != nil {
		return err
	}
	if reply.Error != nil {
		return desktopGuestError(reply.Error)
	}
	display, _, err = s.publishComputerDisplay(ctx, binding, reply.Display)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, display)
}

func (s *Server) resizeComputerViewer(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req struct {
		Width   int   `json:"width"`
		Height  int   `json:"height"`
		Display int64 `json:"display_generation"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Width < 320 || req.Width > 5120 || req.Height < 200 || req.Height > 2880 || req.Display < 1 {
		return registry.ErrInvalid
	}
	if err := s.checkComputerControl(r); err != nil {
		return err
	}
	return s.computerViewerRequest(w, r, p, "resize", req.Width, req.Height, req.Display, "")
}

func (s *Server) launchComputerViewerApp(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req struct {
		ID string `json:"id"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if !computerIdentifier.MatchString(req.ID) {
		return registry.ErrInvalid
	}
	if err := s.checkComputerControl(r); err != nil {
		return err
	}
	return s.computerViewerRequest(w, r, p, "launch", 0, 0, 0, req.ID)
}

type desktopRenewal struct {
	ID             string `json:"id"`
	WorkerRevision int64  `json:"worker_revision"`
	TTL            int64  `json:"ttl_seconds"`
}

func (s *Server) renewDesktopSession(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	ctx := r.Context()
	id := r.PathValue("session")
	session, err := s.desktopFor(ctx, id, p)
	if err != nil {
		return err
	}
	var req struct {
		TTL int64 `json:"ttl_seconds,omitempty"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.TTL < 0 || req.TTL > 86400 {
		return registry.ErrInvalid
	}
	// Establish normal management for legacy sessions before entering the
	// common delivery lock. Renewals already sent can resume through the ledger.
	if !session.workerRev.Valid {
		session, err = s.admitDesktop(ctx, id, p)
		if err != nil {
			return err
		}
	}
	unlock, err := s.lockLeaseDelivery(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	ttl := req.TTL
	intent, err := s.readDesktopIntent(ctx, id)
	if err != nil && session.workerRev.Valid {
		return err
	}
	if ttl == 0 {
		ttl = 900
		if intent.plan.TTLSeconds > 0 {
			ttl = intent.plan.TTLSeconds
		}
	}
	raw, err := s.applyMutation(r, p, req, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if err := desktopValid(ctx, tx, id); err != nil {
			return registry.MutationResult{}, err
		}
		current, err := readDesktopSession(tx.QueryRowContext(ctx, desktopSessions+" WHERE d.id=?", id))
		if err != nil {
			return registry.MutationResult{}, err
		}
		renewalID, err := registry.NewID("desktop-renew-")
		if err != nil {
			return registry.MutationResult{}, err
		}
		renew := desktopRenewal{ID: renewalID, WorkerRevision: current.workerRev.Int64, TTL: ttl}
		if !current.workerRev.Valid {
			deadline := max(current.Expires.UnixMilli(), time.Now().Add(time.Duration(ttl)*time.Second).UnixMilli())
			if _, err := tx.ExecContext(ctx, "UPDATE leases SET expires_at=?,revision=revision+1 WHERE id=?", deadline, current.LeaseID); err != nil {
				return registry.MutationResult{}, err
			}
		}
		return registry.MutationResult{Response: lifecycle.JSON(renew)}, nil
	})
	if err != nil {
		return err
	}
	var renew desktopRenewal
	if err := json.Unmarshal(raw, &renew); err != nil {
		return err
	}
	if renew.WorkerRevision > 0 {
		if err := s.deliverDesktopRenewal(ctx, renew, intent); err != nil {
			return err
		}
	}
	session, err = s.desktopFor(ctx, id, p)
	if err != nil {
		return err
	}
	if err := desktopValid(ctx, s.DB.ReadDB(), id); err != nil {
		return err
	}
	return write(w, http.StatusOK, session)
}

func (s *Server) deliverDesktopRenewal(ctx context.Context, renew desktopRenewal, intent desktopLeaseIntent) error {
	binding, err := intent.target(ctx, s.DB.ReadDB())
	if err != nil {
		return err
	}
	session, err := readDesktopSession(s.DB.ReadDB().QueryRowContext(ctx, desktopSessions+" WHERE d.id=?", intent.id))
	if err != nil {
		return err
	}
	if session.workerRev.Int64 > renew.WorkerRevision {
		return nil
	}
	client, managed, err := s.desktopWorker(binding)
	if err != nil {
		return err
	}
	if !managed {
		return desktopEnded()
	}
	token, err := s.desktopToken(intent)
	if err != nil {
		return err
	}
	defer clear(token)
	var ack desktopProtection
	err = client.Lifecycle(ctx, "RenewRunningLease", renew.ID, intent.scope, map[string]any{
		"protection_id": intent.lease, "principal": intent.owner, "token": string(token),
		"expected_revision": renew.WorkerRevision, "ttl_seconds": renew.TTL,
	}, &ack)
	if err != nil {
		// A prior renew can have been applied at the Worker while its response
		// was lost. Reconcile the exact current lease without issuing it again.
		existing, queryErr := desktopProtectionStatus(ctx, client, intent.scope, intent.lease, intent.owner)
		if queryErr != nil || !existing.matches(intent.lease, intent.scope) || existing.Revision <= renew.WorkerRevision {
			return desktopWorkerError(err)
		}
		ack = existing
	}
	if !ack.matches(intent.lease, intent.scope) || ack.State != "active" || ack.Revision <= renew.WorkerRevision ||
		ack.Expires <= time.Now().UnixMilli() {
		return desktopEnded()
	}
	intent.plan.ExpiresAt = ack.Expires
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := desktopValid(ctx, tx, intent.id); err != nil {
		return err
	}
	update, err := tx.ExecContext(ctx, `UPDATE leases SET expires_at=?,worker_revision=?,revision=revision+1
		WHERE id=? AND worker_revision=? AND state='active'`, ack.Expires, ack.Revision, intent.lease, renew.WorkerRevision)
	if err != nil {
		return err
	}
	if rows, err := update.RowsAffected(); err != nil || rows != 1 {
		return fmt.Errorf("%w: desktop lease revision changed", registry.ErrRevision)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE lifecycle_lease_intents SET request_json=?,receipt_json=? WHERE id=?",
		string(lifecycle.JSON(intent.plan)), string(lifecycle.JSON(ack)), intent.id); err != nil {
		return err
	}
	if err := registry.AppendEvent(ctx, tx, "lease", intent.machine, "", map[string]string{"lease_id": intent.lease, "state": "active"}, false); err != nil {
		return err
	}
	return tx.Commit()
}
