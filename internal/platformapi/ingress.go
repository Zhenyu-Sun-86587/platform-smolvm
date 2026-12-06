package platformapi

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

type ingressRuntime struct {
	vpnListeners      sync.Map
	vpnFailures       sync.Map
	tlsConfig         *tls.Config
	probes            sync.Map
	raw               sync.Map
	certificates      sync.Map
	namedCertificates sync.Map
	domainIssuer      domainIssuer
	namedIssuer       domainIssuer
	botVerifier       *botVerifier
}

type ingressSettings struct {
	Revision      int64  `json:"revision"`
	Mode          string `json:"https_mode"`
	Port          uint16 `json:"https_port"`
	Protocol      string `json:"https_protocol"`
	HTTPSPublic   bool   `json:"https_public"`
	SSHEnabled    bool   `json:"ssh_enabled"`
	SSHRevision   int64  `json:"-"`
	BotProtection string `json:"bot_protection"`
}

func defaultIngressSettings() ingressSettings {
	return ingressSettings{Revision: 1, Mode: "auto", SSHEnabled: true, SSHRevision: 1, BotProtection: "off"}
}

type ingressQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readIngress(ctx context.Context, db ingressQuerier, mid string) (ingressSettings, error) {
	v := defaultIngressSettings()
	err := db.QueryRowContext(ctx, `SELECT revision, https_mode, https_port, https_protocol,
		ssh_enabled, ssh_revision, bot_protection, https_public FROM machine_ingress WHERE machine_id=?`, mid).
		Scan(&v.Revision, &v.Mode, &v.Port, &v.Protocol, &v.SSHEnabled, &v.SSHRevision, &v.BotProtection, &v.HTTPSPublic)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	if err != nil {
		var installed bool
		check := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
			WHERE type='table' AND name='machine_ingress')`).Scan(&installed)
		if check == nil && !installed {
			return v, nil
		}
	}
	return v, err
}

func (s *Server) sshIngressRevision(ctx context.Context, mid string) (int64, error) {
	v, err := readIngress(ctx, s.DB.ReadDB(), mid)
	if err != nil {
		return 0, err
	}
	if !v.SSHEnabled {
		return 0, &lifecycle.Failure{Code: "SSH_INGRESS_DISABLED", Message: "SSH ingress is disabled for this machine"}
	}
	return v.SSHRevision, nil
}

func (s *Server) checkSSHIngress(ctx context.Context, mid string, expected int64) error {
	revision, err := s.sshIngressRevision(ctx, mid)
	if err != nil {
		return err
	}
	if revision != expected {
		return registry.ErrRevision
	}
	return nil
}

func liveIngressMachine(ctx context.Context, tx *sql.Tx, mid string) error {
	var live bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM machines WHERE id=? AND deleted_at IS NULL)", mid).Scan(&live)
	if err == nil && !live {
		err = registry.ErrNotFound
	}
	return err
}

func (s *Server) machineIngressRoutes() {
	s.route("GET /v1/machines/{machine}/ingress", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		mid := r.PathValue("machine")
		if err := p.Authorize(auth.ActionRead, mid); err != nil {
			return err
		}
		m, err := s.DB.GetMachine(r.Context(), mid)
		if err != nil {
			return err
		}
		if m.DeletedAt != nil {
			return registry.ErrNotFound
		}
		settings, err := readIngress(r.Context(), s.DB.ReadDB(), mid)
		if err != nil {
			return err
		}
		raw, err := s.rawIngressViews(r.Context(), m)
		if err != nil {
			return err
		}
		domains, err := s.domainViews(r.Context(), mid)
		if err != nil {
			return err
		}
		probe, err := s.defaultHTTPSView(r.Context(), m, settings)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]any{
			"settings": settings, "default_https": probe, "raw_ports": raw, "domains": domains,
			"bot_protection_available": s.ingress.botVerifier != nil && s.Config.Gateway.AppsDomain != "",
			"raw_available":            s.Config.Gateway.RawPublicHost != "",
			"domains_available":        s.ingress.domainIssuer != nil,
		})
	})
	s.route("PUT /v1/machines/{machine}/ingress/settings", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		mid := r.PathValue("machine")
		if err := p.Authorize(auth.ActionManage, mid); err != nil {
			return err
		}
		expected, err := revision(r)
		if err != nil {
			return err
		}
		var v struct {
			Mode          string `json:"https_mode"`
			Port          uint16 `json:"https_port"`
			Protocol      string `json:"https_protocol"`
			HTTPSPublic   *bool  `json:"https_public"`
			SSHEnabled    *bool  `json:"ssh_enabled"`
			BotProtection string `json:"bot_protection"`
		}
		if err := decode(r, &v); err != nil {
			return err
		}
		if !registry.ValidDefaultHTTPSUpstream(v.Mode, v.Port, v.Protocol) {
			return registry.ErrInvalid
		}
		switch v.BotProtection {
		case "", "off":
		case "on", "sleep_only":
			if s.ingress.botVerifier == nil || s.Config.Gateway.AppsDomain == "" {
				return &lifecycle.Failure{Code: "CAPABILITY_NOT_VERIFIED", Message: "the default HTTPS bot verifier is not configured"}
			}
		default:
			return registry.ErrInvalid
		}
		err = s.mutate(w, r, p, v, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if err := liveIngressMachine(ctx, tx, mid); err != nil {
				return registry.MutationResult{}, err
			}
			current, err := readIngress(ctx, tx, mid)
			if err != nil {
				return registry.MutationResult{}, err
			}
			if current.Revision != expected {
				return registry.MutationResult{}, registry.ErrRevision
			}
			updated := current
			if v.Mode != "" {
				updated.Mode, updated.Port, updated.Protocol = v.Mode, v.Port, v.Protocol
			}
			if v.SSHEnabled != nil && *v.SSHEnabled != current.SSHEnabled {
				updated.SSHEnabled = *v.SSHEnabled
				updated.SSHRevision++
			}
			if v.BotProtection != "" {
				if _, err := tx.ExecContext(ctx, "INSERT INTO machine_bot_protection_overrides(machine_id) VALUES(?) ON CONFLICT DO NOTHING", mid); err != nil {
					return registry.MutationResult{}, err
				}
				updated.BotProtection = v.BotProtection
			}
			if v.HTTPSPublic != nil {
				updated.HTTPSPublic = *v.HTTPSPublic
			}
			if updated != current {
				updated.Revision++
				_, err = tx.ExecContext(ctx, `INSERT INTO machine_ingress VALUES(?,?,?,?,?,?,?,?,?)
					ON CONFLICT(machine_id) DO UPDATE SET revision=excluded.revision, https_mode=excluded.https_mode,
					https_port=excluded.https_port, https_protocol=excluded.https_protocol, ssh_enabled=excluded.ssh_enabled,
					ssh_revision=excluded.ssh_revision, bot_protection=excluded.bot_protection, https_public=excluded.https_public`, mid, updated.Revision,
					updated.Mode, updated.Port, updated.Protocol, updated.SSHEnabled, updated.SSHRevision, updated.BotProtection, updated.HTTPSPublic)
				if err != nil {
					return registry.MutationResult{}, err
				}
				if err := registry.AppendEvent(ctx, tx, "machine", mid, "", map[string]any{"action": "ingress_settings", "revision": updated.Revision}, false); err != nil {
					return registry.MutationResult{}, err
				}
			}
			return registry.MutationResult{Response: lifecycle.JSON(updated)}, nil
		})
		if err == nil {
			s.DB.Notify("authorization")
		}
		return err
	})
	s.defaultPreviewRoute()
	s.rawIngressRoutes()
	s.domainRoutes()
	s.organizationDomainRoutes()
	s.organizationVPNRoutes()
	s.nativeSSHRoutes()
}

// StartIngress reconciles subnet publications without waiting for public traffic or waking a Guest.
func (s *Server) StartIngress(ctx context.Context) {
	go s.reconcileRawIngress(ctx)
	go s.reconcileOrganizationVPN(ctx)
	go s.reconcileDomains(ctx)
	go s.renewHostBoundTrust(ctx)
	if s.Config.Gateway.AppsDomain != "" {
		go s.runMachineEntrances(ctx)
	}
}

func ingressTime(ms int64) *time.Time {
	if ms == 0 {
		return nil
	}
	t := time.UnixMilli(ms).UTC()
	return &t
}
