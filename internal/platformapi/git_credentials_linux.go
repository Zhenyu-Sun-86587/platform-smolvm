package platformapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/gitcredentials"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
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
		owner, err := s.DB.MachineOwnership(ctx, peer.MachineID)
		if err != nil && !errors.Is(err, registry.ErrNotFound) {
			return err
		}
		if owner.Visibility == registry.MachineShared {
			return s.sharedGitHubCredential(ctx, w, peer.MachineID, owner, request, check)
		}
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

func (s *Server) sharedGitHubCredential(ctx context.Context, w http.ResponseWriter, machine string,
	owner registry.MachineOwnership, request gitcredentials.Request, check func(context.Context) error) error {
	installation, configID, record, err := s.organizationGitHubApp(ctx, owner.OrganizationID)
	if errors.Is(err, registry.ErrNotFound) || request.Username != "" && request.Username != "x-access-token" {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	if err != nil {
		return err
	}
	response := gitcredentials.Response{Managed: true}
	if request.Tool != gitcredentials.Identity {
		key, err := sealed.New(s.Config.StateDir).DecryptRecord(githubAppRecord(owner.OrganizationID, configID), record)
		if err != nil {
			return accountError(accounts.ErrUnavailable)
		}
		defer clear(key)
		app, err := accounts.NewGitHubApp(installation, key)
		if err != nil {
			return accountError(accounts.ErrUnavailable)
		}
		token, err := app.Token(ctx, request.Path)
		if errors.Is(err, accounts.ErrRepositoryOutsideInstallation) {
			return auth.ErrForbidden
		}
		if err != nil {
			return accountError(err)
		}
		response = gitcredentials.Response{Username: "x-access-token", Password: token}
	}
	current, err := s.DB.MachineOwnership(ctx, machine)
	if err != nil {
		return err
	}
	if current != owner {
		return auth.ErrForbidden
	}
	_, currentConfig, _, err := s.organizationGitHubApp(ctx, owner.OrganizationID)
	if err != nil {
		return err
	}
	if currentConfig != configID {
		return registry.ErrConflict
	}
	if err := check(ctx); err != nil {
		return err
	}
	return write(w, http.StatusOK, response)
}
