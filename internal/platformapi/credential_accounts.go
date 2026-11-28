package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

// NewAccountService configures the single service shared by management,
// provider runtimes and the attested Guest relay.
func (s *Server) NewAccountService() *accounts.Service {
	github := &accounts.GitHubOAuth{
		ClientID:         os.Getenv("SANDBOX_GITHUB_OAUTH_CLIENT_ID"),
		ClientSecretFile: os.Getenv("SANDBOX_GITHUB_OAUTH_CLIENT_SECRET_FILE"),
		RedirectURI:      strings.TrimRight(s.Config.API.PublicOrigin, "/") + accounts.GitHubCallbackPath,
	}
	return accounts.New(s.DB, sealed.New(s.Config.StateDir), github)
}

func accountChoice(r *http.Request) accounts.Choice {
	return accounts.Choice{Kind: r.PathValue("kind"), Provider: r.PathValue("provider"), MachineID: r.PathValue("machine")}
}

func accountError(err error) error {
	var code string
	switch {
	case errors.Is(err, accounts.ErrReauth):
		code = "ACCOUNT_REAUTH_REQUIRED"
	case errors.Is(err, accounts.ErrUnavailable):
		code = "ACCOUNT_UNAVAILABLE"
	case errors.Is(err, accounts.ErrPrerequisite):
		code = "ACCOUNT_CONFIGURATION_REQUIRED"
	case errors.Is(err, accounts.ErrUnsupported):
		code = "ACCOUNT_AUTH_UNSUPPORTED"
	default:
		return err
	}
	return &lifecycle.Failure{Code: code, Message: err.Error()}
}

func (s *Server) accountRoute(pattern string, run handler) {
	s.route(pattern, func(w http.ResponseWriter, r *http.Request, principal auth.Principal) error {
		if err := principal.Authorize(auth.ActionAdmin, ""); err != nil {
			return err
		}
		return accountError(run(w, r, principal))
	})
}

// RegisterAccountRoutes is called once on the management handler.
func (s *Server) RegisterAccountRoutes(service *accounts.Service) {
	const collection = "/v1/credential-accounts/{kind}/{provider}"
	const item = collection + "/{account}"
	s.accountRoute("GET "+collection, func(w http.ResponseWriter, r *http.Request, _ auth.Principal) error {
		choice := accountChoice(r)
		values, err := service.List(r.Context(), choice.Kind, choice.Provider)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]any{"accounts": values})
	})
	s.accountRoute("GET "+collection+"/capabilities", func(w http.ResponseWriter, r *http.Request, _ auth.Principal) error {
		choice := accountChoice(r)
		value, err := service.Capabilities(choice.Kind, choice.Provider)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
	s.accountRoute("GET "+item, func(w http.ResponseWriter, r *http.Request, _ auth.Principal) error {
		choice := accountChoice(r)
		value, err := service.Get(r.Context(), choice.Kind, choice.Provider, r.PathValue("account"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
	save := func(w http.ResponseWriter, r *http.Request, principal auth.Principal) error {
		var m accounts.Mutation
		if err := decode(r, &m); err != nil {
			// JSON errors may include request values supplied for a credential.
			return registry.ErrInvalid
		}
		id, status := r.PathValue("account"), http.StatusCreated
		var expected int64
		if id != "" {
			var err error
			expected, err = revision(r)
			if err != nil {
				return err
			}
			status = http.StatusOK
		}
		choice := accountChoice(r)
		metadata := m
		metadata.Token = ""
		var tokenHash string
		if m.Token != "" {
			var err error
			tokenHash, err = sealed.New(s.Config.StateDir).Fingerprint([]byte(m.Token))
			if err != nil {
				return err
			}
		}
		fingerprint := struct {
			accounts.Mutation
			TokenHash string `json:"token_hash,omitempty"`
		}{metadata, tokenHash}
		raw, err := s.applyMutation(r, principal, fingerprint, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			value, err := service.SaveManualTx(ctx, tx, choice.Kind, choice.Provider, id, expected, m)
			return registry.MutationResult{Response: lifecycle.JSON(value)}, err
		})
		if err != nil {
			return err
		}
		return write(w, status, raw)
	}
	s.accountRoute("POST "+collection, save)
	s.accountRoute("PUT "+item, save)
	s.accountRoute("DELETE "+item, func(w http.ResponseWriter, r *http.Request, principal auth.Principal) error {
		expected, err := revision(r)
		if err != nil {
			return err
		}
		choice := accountChoice(r)
		_, err = s.applyMutation(r, principal, nil, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			err := service.DeleteTx(ctx, tx, choice.Kind, choice.Provider, r.PathValue("account"), expected)
			return registry.MutationResult{}, err
		})
		if err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	for _, route := range []string{
		"/v1/credential-account-selections/{kind}/{provider}",
		"/v1/machines/{machine}/credential-account-selections/{kind}/{provider}",
	} {
		s.accountRoute("GET "+route, func(w http.ResponseWriter, r *http.Request, _ auth.Principal) error {
			value, err := service.SelectionView(r.Context(), accountChoice(r))
			if err != nil {
				return err
			}
			return write(w, http.StatusOK, value)
		})
		s.accountRoute("PUT "+route, func(w http.ResponseWriter, r *http.Request, principal auth.Principal) error {
			var value accounts.Selection
			if err := decode(r, &value); err != nil {
				return registry.ErrInvalid
			}
			return s.mutate(w, r, principal, value, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
				out, err := service.SetSelectionTx(ctx, tx, accountChoice(r), value)
				return registry.MutationResult{Response: lifecycle.JSON(out)}, err
			})
		})
	}
	s.gitHubOAuthRoutes(service)
}

func (s *Server) gitHubOAuthRoutes(service *accounts.Service) {
	const path = "/v1/credential-accounts/git/github/oauth-logins"
	s.accountRoute("POST "+path, func(w http.ResponseWriter, r *http.Request, principal auth.Principal) error {
		var in struct {
			accounts.Mutation
			AccountID string `json:"account_id,omitempty"`
			Revision  int64  `json:"revision,omitempty"`
		}
		if err := decode(r, &in); err != nil {
			return registry.ErrInvalid
		}
		owner := accounts.LoginOwner{PrincipalID: principal.ID, CredentialID: principal.CredentialID, ControlEpoch: r.Header.Get("If-Control-Epoch")}
		if in.Token != "" {
			return registry.ErrInvalid
		}
		raw, err := s.applyMutation(r, principal, in, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if err := s.accountLoginOwner(ctx, tx, owner); err != nil {
				return registry.MutationResult{}, err
			}
			result, err := service.BeginGitHubLogin(ctx, owner, in.AccountID, in.Revision, in.Mutation)
			result.URL = ""
			return registry.MutationResult{Response: lifecycle.JSON(result)}, err
		})
		if err != nil {
			return err
		}
		var receipt accounts.Login
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return err
		}
		result, err := service.GitHubLogin(receipt.ID, owner)
		if errors.Is(err, registry.ErrNotFound) {
			return &lifecycle.Failure{Code: "ACCOUNT_LOGIN_EXPIRED", Message: "start a new GitHub login"}
		}
		if err != nil {
			return err
		}
		return write(w, http.StatusCreated, result)
	})
	s.accountRoute("GET "+path+"/{login}", func(w http.ResponseWriter, r *http.Request, principal auth.Principal) error {
		value, err := service.GitHubLogin(r.PathValue("login"), accounts.LoginOwner{PrincipalID: principal.ID})
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
	s.mux.HandleFunc("GET "+accounts.GitHubCallbackPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.TLS == nil || len(r.URL.RawQuery) > 4096 {
			fail(w, r, auth.ErrForbidden)
			return
		}
		query := r.URL.Query()
		if err := service.CompleteGitHubLogin(r.Context(), query.Get("state"), query.Get("code"), s.accountLoginOwner); err != nil {
			fail(w, r, accountError(err))
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
}

func (s *Server) accountLoginOwner(ctx context.Context, tx *sql.Tx, owner accounts.LoginOwner) error {
	var query interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	} = s.DB.ReadDB()
	if tx != nil {
		query = tx
	}
	var epoch string
	var maintenance bool
	if err := query.QueryRowContext(ctx, "SELECT control_epoch,maintenance FROM meta WHERE id=1").Scan(&epoch, &maintenance); err != nil {
		return err
	}
	if maintenance {
		return registry.ErrMaintenance
	}
	if epoch != owner.ControlEpoch {
		return registry.ErrControlEpoch
	}
	var allowed bool
	err := query.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM installation_owner i
		JOIN principals p ON p.id=i.principal_id JOIN credentials c ON c.principal_id=p.id
		WHERE i.singleton=1 AND p.id=? AND p.disabled=0 AND c.id=? AND c.kind IN ('api_token','web_session')
		AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at>?))`,
		owner.PrincipalID, owner.CredentialID, time.Now().UnixMilli()).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return auth.ErrForbidden
	}
	return nil
}
