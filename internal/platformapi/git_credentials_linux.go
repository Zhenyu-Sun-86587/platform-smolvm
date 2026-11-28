package platformapi

import (
	"net/http"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/gitcredentials"
	"sandbox-platform/internal/registry"
)

// GitCredentialAuthorizer verifies a Git-specific authorization on the
// attested execution. An optional account ID comes from an authorized session
// choice, never from the Guest request. Authorization must be repeatable so
// expiry, revocation and transport can be checked again before release.
type GitCredentialAuthorizer func(*http.Request, auth.AttestedGuestContext, string, gitcredentials.Request) (accountID string, err error)

// RegisterGitCredentialRoute installs the credential consumer on the
// Guest-only listener after transport verification. The management mux must
// never register this handler.
func (s *Server) RegisterGitCredentialRoute(mux *http.ServeMux, service *accounts.Service, peer auth.AttestedGuestContext, verify guestVerifier, authorize GitCredentialAuthorizer) {
	mux.HandleFunc("POST "+gitcredentials.Path, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		if authorize == nil {
			return auth.ErrForbidden
		}
		var request gitcredentials.Request
		if err := decode(r, &request); err != nil || !request.Valid() {
			return registry.ErrInvalid
		}
		accountID, err := authorize(r, peer, secret, request)
		if err != nil {
			return err
		}
		check := func() error {
			latest, err := verify(r)
			if err != nil {
				return err
			}
			current, err := authorize(r, peer, latest, request)
			if err != nil {
				return err
			}
			if current != accountID {
				return auth.ErrForbidden
			}
			return nil
		}
		choice := accounts.Choice{Kind: accounts.Git, Provider: "github", MachineID: peer.MachineID, AccountID: accountID}
		if request.Tool == gitcredentials.Identity {
			resolved, err := service.Resolve(r.Context(), choice)
			if err != nil {
				return accountError(err)
			}
			if resolved.Account == nil {
				w.WriteHeader(http.StatusNoContent)
				return nil
			}
			if err := check(); err != nil {
				return err
			}
			return write(w, http.StatusOK, gitcredentials.Response{
				CommitName: resolved.Account.CommitName, CommitEmail: resolved.Account.CommitEmail, Managed: true,
			})
		}
		resolved, credential, err := service.Open(r.Context(), choice)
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
		if err := check(); err != nil {
			return err
		}
		current, err := service.Resolve(r.Context(), choice)
		if err != nil {
			return accountError(err)
		}
		if current.Account == nil || current.Account.Ref != resolved.Account.Ref {
			return registry.ErrConflict
		}
		if current.Account.Status == "expired" || current.Account.Status == "reauth_required" {
			return accountError(accounts.ErrReauth)
		}
		return write(w, http.StatusOK, gitcredentials.Response{Username: username, Password: credential.Token})
	}))
}
