package platformapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

func (s *Server) personalAccountRoutes() {
	s.route("GET /v1/account", s.personalAccount)
	s.route("GET /v1/account/config", s.personalAccountConfig)
	s.route("GET /v1/account/ssh-key", s.personalSSHKey)
	s.route("PUT /v1/account/ssh-key", s.linkPersonalSSHKey)
}

func (s *Server) personalAccount(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionRead, ""); err != nil {
		return err
	}
	control, err := s.DB.Control(r.Context())
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, struct {
		auth.Principal
		InstallationID string `json:"installation_id"`
		CanLinkSSHKey  bool   `json:"can_link_ssh_key"`
	}{p, control.InstallationID, p.DeviceID != "" && p.Allows(auth.ActionTokens, "")})
}

type accountTemplate struct {
	ID           string      `json:"template_id"`
	Name         string      `json:"name"`
	Version      int         `json:"version"`
	ImageDigest  string      `json:"image_digest"`
	BootMode     rt.BootMode `json:"boot_mode"`
	BootExplicit bool        `json:"boot_mode_explicit"`
	VerifiedAt   *time.Time  `json:"verified_at,omitempty"`
}

type accountRouteDomain struct {
	ID      string   `json:"route_domain_id"`
	Network string   `json:"network_id"`
	Workers []string `json:"worker_ids"`
}

type accountPlacement struct {
	LocalRuntimeIDs     []string                         `json:"local_runtime_ids"`
	RuntimeProfilesPath string                           `json:"runtime_profiles_path"`
	SystemMode          string                           `json:"default_system_mode"`
	RemoteModes         []string                         `json:"remote_system_modes"`
	Workers             []registry.CreatePlacementStatus `json:"workers"`
	RouteDomains        []accountRouteDomain             `json:"route_domains"`
}

type accountConfig struct {
	DefaultTemplateID *string           `json:"default_template_id"`
	DefaultZone       *string           `json:"default_zone"`
	DefaultBootMode   rt.BootMode       `json:"default_boot_mode"`
	RequiresTemplate  bool              `json:"requires_template"`
	Templates         []accountTemplate `json:"templates"`
	Placement         accountPlacement  `json:"placement"`
}

func (s *Server) personalAccountConfig(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionRead, ""); err != nil {
		return err
	}
	ctx := r.Context()
	defaults, err := s.settings(ctx)
	if err != nil {
		return err
	}
	registered, err := s.DB.ListTemplates(ctx)
	if err != nil {
		return err
	}
	v := accountConfig{DefaultBootMode: defaults.BootMode, RequiresTemplate: true, Templates: make([]accountTemplate, 0, len(registered))}
	for _, record := range registered {
		spec, err := templates.ReadSpec(record)
		if err != nil {
			return err
		}
		v.Templates = append(v.Templates, accountTemplate{record.ID, record.Name, record.Version, record.ImageDigest, spec.BootMode, spec.BootModeExplicit, record.VerifiedAt})
	}
	v.Placement, err = s.accountPlacement(ctx)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, v)
}

func (s *Server) accountPlacement(ctx context.Context) (accountPlacement, error) {
	v := accountPlacement{SystemMode: "explicit_runtime", RemoteModes: []string{}, RouteDomains: []accountRouteDomain{},
		LocalRuntimeIDs: []string{}, RuntimeProfilesPath: "/v1/runtime-profiles"}
	for _, route := range s.Config.Runtime.Custom {
		record, err := s.DB.GetRuntimeInstance(ctx, route.InstanceID)
		if errors.Is(err, registry.ErrNotFound) {
			continue
		}
		if err != nil {
			return v, err
		}
		if record.Status != "registered" || record.BundleRoute() != route.Key() {
			continue
		}
		allowed, err := s.DB.RuntimeBundleRouteAllowed(ctx, record.BundleID)
		if err != nil {
			return v, err
		}
		if allowed {
			v.LocalRuntimeIDs = append(v.LocalRuntimeIDs, record.ID)
		}
	}
	var routes []string
	if len(s.Config.Nodes) != 0 {
		v.SystemMode = placement.Auto
		v.RemoteModes = []string{placement.Auto, placement.Pinned}
		for _, node := range s.Config.Nodes {
			for _, route := range node.Routes {
				routes = append(routes, route.RuntimeInstanceID)
			}
		}
	}
	for _, domain := range s.Config.ManagedRouteDomains {
		item := accountRouteDomain{ID: domain.ID, Network: domain.NetworkID}
		for _, member := range domain.Members {
			item.Workers = append(item.Workers, member.WorkerID)
		}
		v.RouteDomains = append(v.RouteDomains, item)
	}
	workers, err := s.DB.ListCreatePlacementStatus(ctx, routes)
	if err != nil {
		return v, err
	}
	for i := range workers {
		if workers[i].WorkerID == registry.LocalWorkerID {
			local, err := s.getWorkerView(ctx, registry.LocalWorkerID)
			if err != nil {
				return v, err
			}
			workers[i].ObservedState = local.ObservedStatus
		}
	}
	v.Workers = workers
	return v, nil
}

type accountSSHKey struct {
	ID         string `json:"id"`
	DeviceID   string `json:"device_id"`
	PublicKey  string `json:"public_key"`
	Revision   int    `json:"revision"`
	ReplacedID string `json:"replaced_id,omitempty"`
}

func personalKeyDevice(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, p auth.Principal) (registry.Device, error) {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return registry.Device{}, err
	}
	if p.DeviceID == "" {
		return registry.Device{}, auth.ErrForbidden
	}
	device, err := registry.ReadDeviceByCredential(ctx, q, p.ID, p.CredentialID, time.Now())
	if errors.Is(err, registry.ErrNotFound) || err == nil && (!device.Enabled || device.ID != p.DeviceID) {
		return registry.Device{}, auth.ErrUnauthenticated
	}
	return device, err
}

func readPersonalSSHKey(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, p auth.Principal, purpose string) (accountSSHKey, error) {
	v := accountSSHKey{DeviceID: p.DeviceID, Revision: 1}
	err := q.QueryRowContext(ctx, `SELECT id,public_material FROM credentials
		WHERE principal_id=? AND kind='ssh_public_key' AND revoked_at IS NULL
		AND json_extract(scope_json,'$.account_device_id')=?
		AND COALESCE(json_extract(scope_json,'$.purpose'),'')=?`, p.ID, p.DeviceID, purpose).Scan(&v.ID, &v.PublicKey)
	return v, err
}

func (s *Server) personalSSHKey(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	ctx := r.Context()
	purpose := r.URL.Query().Get("purpose")
	if purpose != "" && purpose != "aliases" {
		return registry.ErrInvalid
	}
	if _, err := personalKeyDevice(ctx, s.DB.ReadDB(), p); err != nil {
		return err
	}
	key, err := readPersonalSSHKey(ctx, s.DB.ReadDB(), p, purpose)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, key)
}

func (s *Server) linkPersonalSSHKey(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	purpose := r.URL.Query().Get("purpose")
	if purpose != "" && purpose != "aliases" {
		return registry.ErrInvalid
	}
	if _, err := personalKeyDevice(r.Context(), s.DB.ReadDB(), p); err != nil {
		return err
	}
	var input struct {
		PublicKey string `json:"public_key"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	pub, _, err := normalizeSSHPublicKey(input.PublicKey)
	if err != nil {
		return err
	}
	// Bind replay to the authenticated device even if another device chooses
	// the same idempotency key under the installation owner's principal.
	intent := map[string]string{"public_key": pub, "device_id": p.DeviceID}
	if purpose != "" {
		intent["purpose"] = purpose
	}
	return s.mutate(w, r, p, intent, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		device, err := personalKeyDevice(ctx, tx, p)
		if err != nil {
			return registry.MutationResult{}, err
		}
		key, err := upsertPersonalSSHKey(ctx, tx, p, device.Label, pub, purpose)
		return registry.MutationResult{Response: lifecycle.JSON(key)}, err
	})
}

func upsertPersonalSSHKey(ctx context.Context, tx *sql.Tx, p auth.Principal, label, pub, purpose string) (accountSSHKey, error) {
	current, err := readPersonalSSHKey(ctx, tx, p, purpose)
	if err == nil && current.PublicKey == pub {
		return current, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return accountSSHKey{}, err
	}
	now, err := registry.NextSSHKeyRevision(ctx, tx)
	if err != nil {
		return accountSSHKey{}, err
	}
	if current.ID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE credentials SET revoked_at=? WHERE id=?`, now, current.ID); err != nil {
			return accountSSHKey{}, err
		}
	}
	id, err := registry.NewID("key_")
	if err != nil {
		return accountSSHKey{}, err
	}
	// Credential digests are globally unique. A device credential is distinct
	// even when another device or a legacy registration uses the same key.
	digest := sha256.Sum256([]byte("account-device-ssh-key:" + id + ":" + pub))
	attributes := map[string]string{"account_device_id": p.DeviceID}
	if purpose != "" {
		attributes["purpose"] = purpose
	}
	scope := lifecycle.JSON(attributes)
	if _, err := tx.ExecContext(ctx, `INSERT INTO credentials(id,principal_id,kind,digest,public_material,label,scope_json,created_at)
		VALUES(?,?,'ssh_public_key',?,?,?,?,?)`, id, p.ID, hex.EncodeToString(digest[:]), pub, label, string(scope), now); err != nil {
		return accountSSHKey{}, err
	}
	key := accountSSHKey{ID: id, DeviceID: p.DeviceID, PublicKey: pub, Revision: 1, ReplacedID: current.ID}
	return key, registry.AppendEvent(ctx, tx, "auth", "", "", map[string]string{"action": "device_ssh_key_linked",
		"principal_id": p.ID, "device_id": p.DeviceID, "credential_id": id, "replaced_credential_id": current.ID}, true)
}
