package composio

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
)

const authorizationLifetime = 10 * time.Minute
const connectionPrefix = "appconn_"

var (
	toolkitName     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	connectionAlias = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
)

type Connection struct {
	OrganizationID      string     `json:"organization_id,omitempty"`
	Shared              bool       `json:"shared,omitempty"`
	ID                  string     `json:"id"`
	Toolkit             string     `json:"toolkit"`
	Alias               string     `json:"alias"`
	Status              string     `json:"status"`
	ConnectedAccountID  string     `json:"connected_account_id,omitempty"`
	AuthConfigID        string     `json:"auth_config_id,omitempty"`
	RedirectURL         string     `json:"redirect_url,omitempty"`
	ExpiresAt           *time.Time `json:"expires_at,omitempty"`
	UpdatedAt           time.Time  `json:"updated_at"`
	ProviderUserID      string     `json:"-"`
	CancellationPending bool       `json:"cancellation_pending,omitempty"`
	revision            int64
}

type Authorization struct {
	Toolkit     string `json:"toolkit"`
	Alias       string `json:"alias"`
	CallbackURL string `json:"callback_url,omitempty"`
}

type providerConnection struct {
	ID           string `json:"id"`
	RedirectURL  string `json:"redirectURL"`
	Toolkit      string `json:"toolkit"`
	AuthConfigID string `json:"authConfigID"`
	Status       string `json:"status"`
	Disabled     bool   `json:"disabled"`
}

const connectionColumns = `id,coalesce(organization_id,''),shared,provider_user_id,toolkit,alias,status,COALESCE(connected_account_id,''),
    auth_config_id,redirect_url,expires_at,updated_at,revision,cancel_pending`

func scanConnection(row interface{ Scan(...any) error }) (Connection, error) {
	var value Connection
	var expires, updated int64
	err := row.Scan(&value.ID, &value.OrganizationID, &value.Shared, &value.ProviderUserID, &value.Toolkit, &value.Alias, &value.Status,
		&value.ConnectedAccountID, &value.AuthConfigID, &value.RedirectURL, &expires, &updated, &value.revision, &value.CancellationPending)
	value.UpdatedAt = time.UnixMilli(updated).UTC()
	if value.Status == "pending" {
		deadline := time.UnixMilli(expires).UTC()
		value.ExpiresAt = &deadline
	}
	return value, err
}

func (s *Service) personalID(ctx context.Context, principal string) (string, error) {
	if principal == "" {
		return "", registry.ErrInvalid
	}
	control, err := s.store.Control(ctx)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte("sandbox-composio-personal/1\x00" + control.InstallationID + "\x00" + principal))
	return "sandbox_" + hex.EncodeToString(sum[:]), nil
}

func (s *Service) StartAuthorization(ctx context.Context, principal, key string, request Authorization) (Connection, error) {
	if !toolkitName.MatchString(request.Toolkit) || !connectionAlias.MatchString(request.Alias) ||
		strings.HasPrefix(request.Alias, connectionPrefix) || !validToken(key) {
		return Connection{}, registry.ErrInvalid
	}
	if request.CallbackURL != "" {
		callback, err := url.Parse(request.CallbackURL)
		if err != nil || callback.Hostname() == "" || callback.User != nil || callback.Fragment != "" ||
			(callback.Scheme != "https" && callback.Scheme != "http") {
			return Connection{}, registry.ErrInvalid
		}
	}
	scope := currentScope(ctx)
	ownerKey := principal
	if scope.organization != "" {
		ownerKey = scope.organization + "/" + principal
		if scope.shared {
			ownerKey = scope.organization + "/shared"
		}
	}
	if scope.shared && (scope.organization == "" || request.Alias == "personal") {
		return Connection{}, registry.ErrInvalid
	}
	userID, err := s.personalID(ctx, ownerKey)
	if err != nil {
		return Connection{}, err
	}
	id, err := registry.NewID(connectionPrefix)
	if err != nil {
		return Connection{}, err
	}
	requestJSON, err := json.Marshal(request)
	if err != nil {
		return Connection{}, err
	}
	now := s.now()
	res, err := s.store.DB().ExecContext(ctx, `INSERT INTO composio_connections
	    (id,principal_id,provider_user_id,toolkit,alias,status,authorize_key,authorize_request,expires_at,updated_at,organization_id,shared)
	    VALUES(?,?,?,?,?,'pending',?,?,?,?,NULLIF(?,''),?) ON CONFLICT DO NOTHING`,
		id, principal, userID, request.Toolkit, request.Alias, key, string(requestJSON),
		now.Add(authorizationLifetime).UnixMilli(), now.UnixMilli(), scope.organization, scope.shared)
	if err != nil {
		return Connection{}, err
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return Connection{}, err
	}
	if inserted == 0 {
		var existingID, previous string
		err := s.store.ReadDB().QueryRowContext(ctx, `SELECT id,authorize_request FROM composio_connections
		    WHERE principal_id=? AND authorize_key=? AND `+eligibleConnection, append([]any{principal, key}, connectionScope(ctx, principal)...)...).Scan(&existingID, &previous)
		if errors.Is(err, sql.ErrNoRows) {
			return Connection{}, fmt.Errorf("%w: a connection already uses this toolkit alias", registry.ErrConflict)
		}
		if err != nil {
			return Connection{}, err
		}
		if previous != string(requestJSON) {
			return Connection{}, registry.ErrIdempotency
		}
		return s.RefreshConnection(ctx, principal, existingID)
	}

	var remote providerConnection
	err = s.Invoke(ctx, "connection.authorize", map[string]string{
		"userID": userID, "toolkit": request.Toolkit, "alias": request.Alias, "callbackURL": request.CallbackURL,
	}, &remote)
	status := "pending"
	if err != nil || !validToken(remote.ID) || !validRedirect(remote.RedirectURL) {
		status = "unknown"
		var provider *ProviderError
		if errors.Is(err, ErrProjectUnconfigured) || errors.Is(err, ErrProviderUnavailable) ||
			errors.As(err, &provider) && provider.Status >= 400 && provider.Status < 500 &&
				provider.Status != 408 && provider.Status != 409 {
			status = "failed"
		}
		remote.RedirectURL = ""
		if !validToken(remote.ID) {
			remote.ID = ""
		}
	}
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, saveErr := s.store.DB().ExecContext(save, `UPDATE composio_connections
	    SET connected_account_id=NULLIF(?,''), redirect_url=?, status=?, updated_at=?, revision=revision+1
	    WHERE id=? AND status='pending' AND connected_account_id IS NULL`,
		remote.ID, remote.RedirectURL, status, s.now().UnixMilli(), id)
	if saveErr != nil {
		return Connection{}, saveErr
	}
	value, getErr := s.GetConnection(save, principal, id)
	if getErr != nil {
		return Connection{}, getErr
	}
	// The durable connection record is the receipt for this authorization attempt.
	// The caller can still inspect or cancel it if the provider outcome is unknown.
	return value, nil
}

func validRedirect(raw string) bool {
	redirect, err := url.Parse(raw)
	return err == nil && redirect.Scheme == "https" && redirect.Hostname() != "" && redirect.User == nil
}

func validToken(value string) bool {
	return value != "" && len(value) <= 256 && strings.TrimSpace(value) == value &&
		!strings.ContainsAny(value, "\x00\r\n\t")
}

func (s *Service) GetConnection(ctx context.Context, principal, id string) (Connection, error) {
	return scanConnection(s.store.ReadDB().QueryRowContext(ctx, `SELECT `+connectionColumns+
		` FROM composio_connections WHERE id=? AND `+eligibleConnection, append([]any{id}, connectionScope(ctx, principal)...)...))
}

func (s *Service) ListConnections(ctx context.Context, principal, toolkit string) ([]Connection, error) {
	if toolkit != "" && !toolkitName.MatchString(toolkit) {
		return nil, registry.ErrInvalid
	}
	rows, err := s.store.ReadDB().QueryContext(ctx, `SELECT `+connectionColumns+
		` FROM composio_connections WHERE `+eligibleConnection+` AND (?='' OR toolkit=?) ORDER BY toolkit,alias,id`, append(connectionScope(ctx, principal), toolkit, toolkit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []Connection{}
	for rows.Next() {
		value, err := scanConnection(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func (s *Service) RefreshConnection(ctx context.Context, principal, id string) (Connection, error) {
	value, err := s.GetConnection(ctx, principal, id)
	if err != nil || (value.Status != "pending" && value.Status != "active" && value.Status != "expired") {
		return value, err
	}
	deadlineElapsed := value.ExpiresAt != nil && !value.ExpiresAt.After(s.now())
	status, authConfig := value.Status, value.AuthConfigID
	if value.ConnectedAccountID != "" {
		var remote providerConnection
		err := s.Invoke(ctx, "connection.get", map[string]string{"id": value.ConnectedAccountID}, &remote)
		var failure *ProviderError
		switch {
		case errors.As(err, &failure) && failure.Status == 404:
			status = "expired"
		case err != nil:
			return Connection{}, err
		case remote.ID != value.ConnectedAccountID || remote.Toolkit != value.Toolkit:
			return Connection{}, ErrOutcomeUnknown
		case value.AuthConfigID != "" && remote.AuthConfigID != value.AuthConfigID:
			status = "expired"
		default:
			authConfig = remote.AuthConfigID
			switch remote.Status {
			case "ACTIVE":
				if authConfig == "" {
					return Connection{}, ErrOutcomeUnknown
				}
				status = "active"
			case "INITIALIZING", "INITIATED":
				if deadlineElapsed || value.Status == "active" {
					status = "expired"
				}
			case "EXPIRED", "REVOKED", "INACTIVE":
				status = "expired"
			case "FAILED":
				status = "failed"
			default:
				return Connection{}, ErrOutcomeUnknown
			}
			if remote.Disabled {
				status = "expired"
			}
		}
	} else if deadlineElapsed {
		status = "unknown"
	}
	if status == value.Status && authConfig == value.AuthConfigID {
		return value, nil
	}
	_, err = s.store.DB().ExecContext(ctx, `UPDATE composio_connections SET status=?,auth_config_id=?,
	    redirect_url=CASE WHEN ?='pending' THEN redirect_url ELSE '' END,updated_at=?,revision=revision+1
	    WHERE id=? AND revision=? AND (?<>'active' OR NOT EXISTS (
	      SELECT 1 FROM composio_connections WHERE `+eligibleConnection+` AND toolkit=? AND alias=?
	       AND id<>? AND status IN ('active','pending','unknown')
	    ))`, append(append([]any{status, authConfig, status, s.now().UnixMilli(), id, value.revision, status},
		connectionScope(ctx, principal)...), value.Toolkit, value.Alias, id)...)
	if err != nil {
		return Connection{}, err
	}
	return s.GetConnection(ctx, principal, id)
}

func (s *Service) CancelConnection(ctx context.Context, principal, id string) (Connection, error) {
	value, err := s.GetConnection(ctx, principal, id)
	if err != nil {
		return Connection{}, err
	}
	if value.Status != "canceled" {
		revoke := value.Shared && (value.Status == "active" || value.Status == "expired")
		if !revoke && value.Status != "pending" && value.Status != "unknown" ||
			value.Status == "pending" && value.ConnectedAccountID == "" {
			return Connection{}, registry.ErrConflict
		}
		res, err := s.store.DB().ExecContext(ctx, `UPDATE composio_connections
		    SET status='canceled',redirect_url='',cancel_pending=connected_account_id IS NOT NULL,
		        updated_at=?,revision=revision+1
		    WHERE id=? AND status=?`, s.now().UnixMilli(), id, value.Status)
		if err != nil {
			return Connection{}, err
		}
		if count, err := res.RowsAffected(); err != nil || count != 1 {
			return Connection{}, errors.Join(registry.ErrConflict, err)
		}
		value.CancellationPending = value.ConnectedAccountID != ""
	}
	if value.CancellationPending {
		var failure *ProviderError
		err := s.Invoke(ctx, "connection.cancel", map[string]string{"id": value.ConnectedAccountID}, nil)
		if err != nil && (!errors.As(err, &failure) || failure.Status != 404) {
			return Connection{}, err
		}
		if _, err := s.store.DB().ExecContext(ctx, `UPDATE composio_connections
		    SET cancel_pending=0,updated_at=?,revision=revision+1 WHERE id=? AND cancel_pending=1`,
			s.now().UnixMilli(), id); err != nil {
			return Connection{}, err
		}
	}
	return s.GetConnection(ctx, principal, id)
}

// ResolveConnection accepts an exact personal connection ID or explicit alias.
// Forms without a selector never follow a provider's implicit account default.
func (s *Service) ResolveConnection(ctx context.Context, principal, toolkit, selector string) (Connection, error) {
	ctx, selector, err := selectorScope(ctx, selector)
	if err != nil {
		return Connection{}, err
	}
	if !toolkitName.MatchString(toolkit) || !validToken(selector) {
		return Connection{}, registry.ErrInvalid
	}
	var id string
	if strings.HasPrefix(selector, connectionPrefix) {
		id = selector
	} else {
		err = s.store.ReadDB().QueryRowContext(ctx, `SELECT id FROM composio_connections
		    WHERE `+eligibleConnection+` AND toolkit=? AND alias=? AND status IN ('active','pending','unknown')`,
			append(connectionScope(ctx, principal), toolkit, selector)...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			// Preserve the authorization-required error for an expired alias.
			err = s.store.ReadDB().QueryRowContext(ctx, `SELECT id FROM composio_connections
			    WHERE `+eligibleConnection+` AND toolkit=? AND alias=? ORDER BY updated_at DESC,id DESC LIMIT 1`,
				append(connectionScope(ctx, principal), toolkit, selector)...).Scan(&id)
		}
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Connection{}, registry.ErrNotFound
		}
		return Connection{}, err
	}
	value, err := s.GetConnection(ctx, principal, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && value.Toolkit != toolkit) {
		return Connection{}, registry.ErrNotFound
	}
	if err != nil {
		return Connection{}, err
	}
	value, err = s.RefreshConnection(ctx, principal, id)
	if err != nil {
		return Connection{}, err
	}
	if value.Status != "active" || value.ConnectedAccountID == "" {
		return value, ErrConnectionInactive
	}
	return value, nil
}
