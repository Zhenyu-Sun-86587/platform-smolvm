package platformapi

import (
	"net/http"
	"time"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/gitcredentials"
	"sandbox-platform/internal/registry"
)

func (s *Server) guestGitCredentialRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	mux.HandleFunc("POST "+gitcredentials.Path, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		if s.accounts == nil {
			return auth.ErrForbidden
		}
		var request gitcredentials.Request
		if err := decode(r, &request); err != nil || !request.Valid() {
			return registry.ErrInvalid
		}
		_, check, release, err := s.beginGuestResourceCall(r, peer, secret, verify, auth.GuestGitCredentials, peer.MachineID, 30*time.Second)
		if err != nil {
			return err
		}
		defer release()
		ctx, cancel := watchGuestAuthority(r.Context(), check)
		defer cancel(nil)
		choice := accounts.Choice{Kind: accounts.Git, Provider: "github", MachineID: peer.MachineID}
		if request.Tool == gitcredentials.Identity {
			resolved, err := s.accounts.Resolve(ctx, choice)
			if err != nil {
				return accountError(err)
			}
			if resolved.Account == nil {
				w.WriteHeader(http.StatusNoContent)
				return nil
			}
			if err := check(ctx); err != nil {
				return err
			}
			return write(w, http.StatusOK, gitcredentials.Response{
				CommitName: resolved.Account.CommitName, CommitEmail: resolved.Account.CommitEmail, Managed: true,
			})
		}
		resolved, credential, err := s.accounts.Open(ctx, choice)
		if err != nil {
			return accountError(err)
		}
		if resolved.Account == nil {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		username := resolved.Account.Identity
		if username == "" || request.Username == "x-access-token" {
			username = "x-access-token"
		}
		if request.Username != "" && request.Username != username {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		current, err := s.accounts.Resolve(ctx, choice)
		if err != nil {
			return accountError(err)
		}
		if current.Account == nil || current.Account.Ref != resolved.Account.Ref {
			return registry.ErrConflict
		}
		if err := check(ctx); err != nil {
			return err
		}
		if current.Account.Status == "expired" || current.Account.Status == "reauth_required" {
			return accountError(accounts.ErrReauth)
		}
		return write(w, http.StatusOK, gitcredentials.Response{Username: username, Password: credential.Token})
	}))
}
