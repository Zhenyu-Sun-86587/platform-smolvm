package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

func (s *Server) guestAgentRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	s.registerAgentRoutes(func(pattern string, serve handler) {
		mux.HandleFunc(pattern, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
			ctx := r.Context()
			issuer, err := s.Auth.AuthenticateGuestCredential(ctx, peer, secret)
			if err != nil {
				return err
			}
			if issuer.Action != auth.GuestAgentSession || issuer.ReceiptOperation != "" {
				return auth.ErrForbidden
			}
			machine := r.PathValue("machine")
			if session := r.PathValue("session"); session != "" {
				row, err := s.agentIndex().Get(ctx, session)
				if errors.Is(err, sql.ErrNoRows) || err == nil && row.PrincipalID != issuer.ID {
					return auth.ErrForbidden
				}
				if err != nil {
					return err
				}
				machine = row.MachineID
			}
			if machine == "" {
				machine = r.URL.Query().Get("machine_id")
			}
			caller, err := s.Auth.AuthenticateGuest(ctx, peer, secret, auth.GuestAgentSession, machine)
			if err != nil {
				return err
			}
			check := s.guestResourceCheck(r, peer, secret, verify, caller)
			if err := check(ctx); err != nil {
				return err
			}
			ctx, cancel := watchGuestAuthority(ctx, check)
			defer cancel(nil)
			authority := agentDelegation{credential: caller.CredentialID, check: check, admitStart: s.guestOperationAdmission(peer, secret, caller, 0)}
			var release func()
			defer func() {
				if release != nil {
					release()
				}
			}()
			if r.Method == http.MethodGet {
				_, release, err = s.Auth.BeginGuestCall(ctx, peer, secret, caller.Action, machine, 2*time.Minute, 0, func(tx *sql.Tx, g auth.GuestPrincipal) error {
					return registry.AppendEvent(ctx, tx, "auth", machine, "", map[string]string{"action": g.Action, "grant_id": g.GrantID}, true)
				})
				if err != nil {
					return err
				}
			} else {
				authority.admitMutation = func(ctx context.Context, tx *sql.Tx) error {
					allowed, err := registry.GuestDataNetworkAllowedTx(ctx, tx, peer.MachineID, machine)
					if err != nil {
						return err
					}
					if !allowed {
						return auth.ErrForbidden
					}
					release, err = s.Auth.ReserveGuestMutationCallTx(ctx, tx, peer, secret, caller, 2*time.Minute)
					return err
				}
			}
			principal := auth.Principal{ID: caller.ID, Scope: auth.Scope{Access: auth.AccessManage, MachineID: machine}}
			return serve(w, r.WithContext(context.WithValue(ctx, agentDelegationKey{}, &authority)), principal)
		}))
	})
}
