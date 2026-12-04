package platformapi

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
)

func (s *Server) guestAutomationLaunchRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	wrap := func(pattern string, serve func(http.ResponseWriter, *http.Request, auth.Principal, string, auth.GuestPrincipal, func(context.Context) error) error) {
		mux.HandleFunc(pattern, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
			if machine := r.PathValue("machine"); machine != "" && peer.MachineID != machine {
				return auth.ErrForbidden
			}
			caller, err := s.Auth.AuthenticateGuest(r.Context(), peer, secret, auth.GuestAutomation, peer.MachineID)
			if err != nil {
				return err
			}
			p, err := s.Auth.GuestAutomationActor(r.Context(), caller.ID, caller.GrantID, peer.MachineID)
			if err != nil {
				return err
			}
			check := s.guestResourceCheck(r, peer, secret, verify, caller)
			return serve(w, r, p, secret, caller, check)
		}))
	}
	wrap("POST /v1/machines/{machine}/automations/run", func(w http.ResponseWriter, r *http.Request, p auth.Principal,
		secret string, caller auth.GuestPrincipal, _ func(context.Context) error) error {
		return s.runAutomationRequest(w, r, p, caller.GrantID, s.guestOperationAdmission(peer, secret, caller, 0))
	})
	wrap("GET /v1/automation-runs/{run}", func(w http.ResponseWriter, r *http.Request, p auth.Principal,
		_ string, _ auth.GuestPrincipal, _ func(context.Context) error) error {
		return s.readAutomationRun(w, r, p, r.PathValue("run"))
	})
	wrap("GET /v1/machines/{machine}/automation-runs/by-request/{request}", func(w http.ResponseWriter, r *http.Request, p auth.Principal,
		_ string, _ auth.GuestPrincipal, _ func(context.Context) error) error {
		return s.readAutomationRun(w, r, p, automation.RunID(peer.MachineID, p.ID, r.PathValue("request")))
	})
	wrap("GET /v1/automations/{job}", func(w http.ResponseWriter, r *http.Request, p auth.Principal,
		_ string, _ auth.GuestPrincipal, _ func(context.Context) error) error {
		job, err := s.automationJob(r, p, auth.ActionRead)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, job)
	})
	for pattern, jobLogs := range map[string]bool{"GET /v1/automation-runs/{run}/logs": false, "GET /v1/automations/{job}/logs": true} {
		wrap(pattern, func(w http.ResponseWriter, r *http.Request, p auth.Principal,
			_ string, _ auth.GuestPrincipal, check func(context.Context) error) error {
			var run automation.Run
			if jobLogs {
				job, err := s.automationJob(r, p, auth.ActionRead)
				if err != nil {
					return err
				}
				run = automation.Run{MachineID: job.MachineID, TaskID: job.TaskID, Generation: job.Generation}
			} else {
				row, err := s.automationRun(r, p, r.PathValue("run"))
				if err != nil {
					return err
				}
				run = row.Run
			}
			ctx, cancel := watchGuestAuthority(r.Context(), check)
			defer cancel(nil)
			return s.automationLogs(w, r.WithContext(ctx), run, check)
		})
	}
	for _, pattern := range []string{"POST /v1/automations/{job}/stop", "DELETE /v1/automations/{job}"} {
		wrap(pattern, func(w http.ResponseWriter, r *http.Request, p auth.Principal,
			secret string, caller auth.GuestPrincipal, _ func(context.Context) error) error {
			return s.stopAutomationWithAdmission(w, r, p, r.Method == http.MethodDelete, func(ctx context.Context, tx *sql.Tx) (func(), error) {
				return s.Auth.ReserveGuestMutationCallTx(ctx, tx, peer, secret, caller, time.Minute)
			})
		})
	}
}
