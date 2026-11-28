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
			if endpoint.mutation {
				return s.guestMutateFileV2(w, r, endpoint, peer, secret, verify, target)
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

func (s *Server) guestMutateFileV2(w http.ResponseWriter, r *http.Request, endpoint fileV2Route,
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
	return s.serveFileV2(w, r.WithContext(call), endpoint, fileV2Authority{
		// Guest credentials are rechecked through their proof and delegation
		// grant, not the APIToken/WebSession scope used by the mutation ledger.
		principal: auth.Principal{ID: caller.ID},
		check:     check,
		access: func(ctx context.Context) (registry.Binding, func(), error) {
			return s.AccessGuest(ctx, principal, target, check)
		},
		admit: func(ctx context.Context, tx *sql.Tx) error {
			allowed, err := registry.GuestDataNetworkAllowedTx(ctx, tx, peer.MachineID, target)
			if err != nil {
				return err
			}
			if !allowed {
				return auth.ErrForbidden
			}
			release, err = s.Auth.ReserveGuestMutationCallTx(ctx, tx, peer, secret, caller, guestFileV2Duration)
			return err
		},
	})
}
