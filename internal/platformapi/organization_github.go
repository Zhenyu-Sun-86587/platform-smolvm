package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

const organizationGitHubAppPath = "/v1/integrations/github-app"

func (s *Server) organizationGitHubApp(ctx context.Context, org string) (accounts.GitHubInstallation, string, []byte, error) {
	var installation accounts.GitHubInstallation
	var configID string
	var encrypted []byte
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT app_id,installation_id,account,config_id,private_key
		FROM organization_github_apps WHERE organization_id=?`, org).
		Scan(&installation.AppID, &installation.InstallationID, &installation.Account, &configID, &encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		err = registry.ErrNotFound
	}
	return installation, configID, encrypted, err
}

func (s *Server) organizationGitHubRoutes() {
	admin := func(route string, run handler) {
		s.route(route, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			if err := p.AuthorizeOrganizationAdmin(); err != nil {
				return err
			}
			return accountError(run(w, r, p))
		})
	}
	admin("GET "+organizationGitHubAppPath, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		installation, _, _, err := s.organizationGitHubApp(r.Context(), p.OrganizationID)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, installation)
	})
	admin("PUT "+organizationGitHubAppPath, s.installOrganizationGitHubApp)
	admin("DELETE "+organizationGitHubAppPath, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		_, err := s.applyAccessMutation(r, p, nil, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if _, err := auth.OrganizationAdminTx(ctx, tx, p); err != nil {
				return registry.MutationResult{}, err
			}
			_, err := tx.ExecContext(ctx, "DELETE FROM organization_github_apps WHERE organization_id=?", p.OrganizationID)
			return registry.MutationResult{}, err
		})
		if err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

func (s *Server) installOrganizationGitHubApp(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var input struct {
		accounts.GitHubInstallation
		PrivateKey string `json:"private_key"`
	}
	if err := decode(r, &input); err != nil || len(input.PrivateKey) > 16<<10 {
		return registry.ErrInvalid
	}
	key := []byte(input.PrivateKey)
	defer clear(key)
	app, err := accounts.NewGitHubApp(input.GitHubInstallation, key)
	if err != nil {
		return registry.ErrInvalid
	}
	secrets := sealed.New(s.Config.StateDir)
	fingerprint, err := secrets.Fingerprint(key)
	if err != nil {
		return accounts.ErrUnavailable
	}
	installation, err := app.Inspect(r.Context())
	if err != nil {
		return err
	}
	configID, err := registry.NewID("ghapp_")
	if err != nil {
		return err
	}
	encrypted, err := secrets.EncryptRecord(githubAppRecord(p.OrganizationID, configID), key)
	if err != nil {
		return accounts.ErrUnavailable
	}
	identity := struct {
		accounts.GitHubInstallation
		KeyFingerprint string `json:"key_fingerprint"`
	}{installation, fingerprint}
	saved, err := s.applyAccessMutation(r, p, identity, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if _, err := auth.OrganizationAdminTx(ctx, tx, p); err != nil {
			return registry.MutationResult{}, err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO organization_github_apps(organization_id,app_id,installation_id,account,config_id,private_key)
			VALUES(?,?,?,?,?,?) ON CONFLICT(organization_id) DO UPDATE SET app_id=excluded.app_id,
			 installation_id=excluded.installation_id,account=excluded.account,config_id=excluded.config_id,private_key=excluded.private_key`,
			p.OrganizationID, installation.AppID, installation.InstallationID, installation.Account, configID, encrypted)
		return registry.MutationResult{Response: lifecycle.JSON(installation)}, err
	})
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, saved)
}

func githubAppRecord(org, configID string) string {
	return "github-app/" + org + "/" + configID
}
