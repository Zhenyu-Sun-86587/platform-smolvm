package platformapi

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

func (s *Server) guestRawIngressRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	mux.HandleFunc("PUT /v1/guest/ingress/raw/{port}", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		ctx := r.Context()
		caller, err := s.Auth.AuthenticateGuest(ctx, peer, secret, auth.GuestPublishIngress, peer.MachineID)
		if err != nil {
			return err
		}
		if r.URL.RawQuery != "" || r.Header.Get("If-Match") != "" {
			return registry.ErrInvalid
		}
		port, request, flags, err := decodeRawIngress(r)
		if err != nil {
			return err
		}
		mutation := envelope(r, auth.Principal{ID: caller.ID}, request)
		mutation.PrincipalScope = lifecycle.JSON(struct {
			Grant    string `json:"grant"`
			Revision int64  `json:"revision"`
		}{caller.GrantID, caller.Revision})
		var release func()
		defer func() {
			if release != nil {
				release()
			}
		}()
		raw, _, err := s.DB.Mutate(ctx, mutation, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			var err error
			release, err = s.Auth.ReserveGuestMutationCallTx(ctx, tx, peer, secret, caller, time.Minute)
			if err != nil {
				return registry.MutationResult{}, err
			}
			return s.mutateRawMapping(ctx, tx, peer.MachineID, port, flags, 0, false)
		})
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, raw)
	}))
}
