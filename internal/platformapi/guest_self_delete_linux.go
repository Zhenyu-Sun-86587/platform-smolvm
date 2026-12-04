package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) guestSelfDeleteReceiptRoutes() {
	s.route("GET /v1/machines/{machine}/guest-self-delete-operation", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize("read", machine); err != nil {
			return err
		}
		op, err := s.DB.GuestSelfDeleteOperation(r.Context(), machine, r.Header.Get("If-Control-Epoch"), r.Header.Get("Idempotency-Key"))
		if err != nil {
			return err
		}
		w.Header().Set("Location", "/v1/operations/"+op.ID)
		return write(w, http.StatusOK, op)
	})
	s.route("POST /v1/machines/{machine}/guest-self-delete-operation", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize("manage", machine); err != nil {
			return err
		}
		op, err := s.DB.GuestSelfDeleteOperation(r.Context(), machine, r.Header.Get("If-Control-Epoch"), r.Header.Get("Idempotency-Key"))
		if err != nil {
			return err
		}
		return s.deliverGuestSelfDeleteReceipt(w, r, op)
	})
}

func (s *Server) guestSelfDeleteRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	mux.HandleFunc("POST "+registry.GuestSelfDeletePath, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		var input struct {
			Confirm string `json:"confirm"`
		}
		if err := decode(r, &input); err != nil {
			return err
		}
		if strings.TrimSpace(input.Confirm) == "" || r.URL.RawQuery != "" || len(r.Header.Values("X-Guest-Target-Machine")) != 0 {
			return registry.ErrInvalid
		}

		ctx := r.Context()
		caller, err := s.Auth.AuthenticateGuest(ctx, peer, secret, auth.GuestDelete, peer.MachineID)
		if err != nil {
			return err
		}
		request := lifecycle.GuestSelfDeleteRequest{
			BindingID: peer.BindingID, BindingGeneration: peer.Generation,
			Name:      input.Confirm,
			Execution: rt.ExecutionRef{InstanceID: peer.RuntimeObjectID, IncarnationID: peer.IncarnationID, ExecutionEpoch: peer.ExecutionEpoch},
		}
		stored := struct {
			SelfDelete lifecycle.GuestSelfDeleteRequest `json:"guest_self_delete"`
		}{SelfDelete: request}
		mutation := envelope(r, auth.Principal{ID: caller.ID}, stored)
		op, _, err := s.DB.Accept(ctx, registry.AcceptRequest{
			RequireGuestSelfDeleteReceipt: true,
			Kind:                          "delete", MachineID: peer.MachineID, ExpectedGeneration: peer.Generation, ExpectedPowerState: registry.PowerRunning,
			PrincipalID: mutation.PrincipalID, Epoch: mutation.Epoch, Scope: "POST " + registry.GuestSelfDeletePath, Key: mutation.Key, Request: mutation.Request,
			AdmitRuntime: s.AdmitRuntime, AdmitGuest: s.guestOperationAdmission(peer, secret, caller, 0),
			AdmitNative: func(b registry.Binding, _ string) error {
				if b.BundleRoute().Owner() != peer.WorkerID || !request.MatchesBinding(b) {
					return registry.ErrStaleObservation
				}
				return s.AdmitGuestSelfDelete(b)
			},
			OnAccepted: func(ctx context.Context, tx *sql.Tx, _ registry.Operation) error {
				var name string
				if err := tx.QueryRowContext(ctx, "SELECT name FROM machines WHERE id=?", peer.MachineID).Scan(&name); err != nil {
					return err
				}
				if name != input.Confirm {
					return registry.ErrInvalid
				}
				return nil
			},
		})
		if err != nil {
			return err
		}
		return s.deliverGuestSelfDeleteReceipt(w, r, op)
	}))
}

func (s *Server) deliverGuestSelfDeleteReceipt(w http.ResponseWriter, r *http.Request, op registry.Operation) error {
	body, err := json.Marshal(op)
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/operations/"+op.ID)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusAccepted)
	if n, err := w.Write(body); err != nil || n != len(body) {
		return nil
	}
	if err := http.NewResponseController(w).Flush(); err != nil || op.Stage != registry.GuestSelfDeleteReceiptPending {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	if err := s.DB.ConfirmGuestSelfDeleteReceipt(ctx, op.ID); err != nil {
		slog.Warn("Guest self-delete receipt awaits replay", "operation", op.ID, "error", err)
	}
	return nil
}
