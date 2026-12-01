package platformapi

import (
	"net/http"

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
}

func (s *Server) guestSelfDeleteRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	mux.HandleFunc("POST "+registry.GuestSelfDeletePath, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		var input struct {
			Confirm bool `json:"confirm"`
		}
		if err := decode(r, &input); err != nil {
			return err
		}
		if !input.Confirm || r.URL.RawQuery != "" || len(r.Header.Values("X-Guest-Target-Machine")) != 0 {
			return registry.ErrInvalid
		}

		ctx := r.Context()
		caller, err := s.Auth.AuthenticateGuest(ctx, peer, secret, auth.GuestDelete, peer.MachineID)
		if err != nil {
			return err
		}
		request := lifecycle.GuestSelfDeleteRequest{
			BindingID: peer.BindingID, BindingGeneration: peer.Generation,
			Execution: rt.ExecutionRef{InstanceID: peer.RuntimeObjectID, IncarnationID: peer.IncarnationID, ExecutionEpoch: peer.ExecutionEpoch},
		}
		stored := struct {
			SelfDelete lifecycle.GuestSelfDeleteRequest `json:"guest_self_delete"`
		}{SelfDelete: request}
		mutation := envelope(r, auth.Principal{ID: caller.ID}, stored)
		op, _, err := s.DB.Accept(ctx, registry.AcceptRequest{
			Kind: "delete", MachineID: peer.MachineID, ExpectedGeneration: peer.Generation, ExpectedPowerState: registry.PowerRunning,
			PrincipalID: mutation.PrincipalID, Epoch: mutation.Epoch, Scope: "POST " + registry.GuestSelfDeletePath, Key: mutation.Key, Request: mutation.Request,
			AdmitRuntime: s.AdmitRuntime, AdmitGuest: s.guestOperationAdmission(peer, secret, caller, 0),
			AdmitNative: func(b registry.Binding, _ string) error {
				if b.BundleRoute().Owner() != peer.WorkerID || !request.MatchesBinding(b) {
					return registry.ErrStaleObservation
				}
				return s.AdmitGuestSelfDelete(b)
			},
		})
		if err != nil {
			return err
		}
		w.Header().Set("Location", "/v1/operations/"+op.ID)
		return write(w, http.StatusAccepted, op)
	}))
}
