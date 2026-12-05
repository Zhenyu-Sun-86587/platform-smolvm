package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/backups"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) organizationDefaultRoutes() {
	s.organizationRoute("GET /v1/organizations/{organization}/defaults", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := readOrganization(p); err != nil {
			return err
		}
		defaults, err := s.DB.OrganizationDefaults(r.Context(), p.OrganizationID)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, defaults)
	})
	s.organizationRoute("PATCH /v1/organizations/{organization}/defaults", s.patchOrganizationDefaults)
	s.organizationRoute("GET /v1/organizations/{organization}/machine-quota", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := readOrganization(p); err != nil {
			return err
		}
		quota, err := s.DB.OrganizationMachineQuota(r.Context(), p.OrganizationID)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, quota)
	})
	s.organizationRoute("POST /v1/organizations/{organization}/machine-quota/requests", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.AuthorizeOrganizationAdmin(); err != nil || p.OrganizationRole != registry.OrganizationOwner {
			return auth.ErrForbidden
		}
		var v struct {
			Limit  int    `json:"requested_limit"`
			Reason string `json:"reason"`
		}
		if err := decode(r, &v); err != nil {
			return err
		}
		return s.mutate(w, r, p, v, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if err := organizationRoleInTx(ctx, tx, p, true); err != nil {
				return registry.MutationResult{}, err
			}
			quota, err := registry.RequestOrganizationMachineQuota(ctx, tx, p.OrganizationID, p.ID, v.Limit, strings.TrimSpace(v.Reason))
			return registry.MutationResult{Response: lifecycle.JSON(quota)}, err
		})
	})
	s.route("POST /v1/operator/organizations/{organization}/machine-quota/requests/{request}/decision", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionAdmin, ""); err != nil {
			return err
		}
		var v struct {
			Approve *bool `json:"approve"`
		}
		if err := decode(r, &v); err != nil {
			return err
		}
		if v.Approve == nil {
			return registry.ErrInvalid
		}
		return s.mutate(w, r, p, v, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			quota, err := registry.DecideOrganizationMachineQuota(ctx, tx, r.PathValue("organization"), r.PathValue("request"), p.ID, *v.Approve)
			return registry.MutationResult{Response: lifecycle.JSON(quota)}, err
		})
	})
	s.organizationTeamDefaultRoutes()
}

func readOrganization(p auth.Principal) error {
	if err := p.Authorize(auth.ActionRead, ""); err != nil {
		return err
	}
	if p.OrganizationID == "" {
		return registry.ErrNotFound
	}
	return nil
}

func organizationRoleInTx(ctx context.Context, tx *sql.Tx, p auth.Principal, ownerOnly bool) error {
	role, err := auth.OrganizationAdminTx(ctx, tx, p)
	if err != nil {
		return err
	}
	if ownerOnly && role != registry.OrganizationOwner {
		return auth.ErrForbidden
	}
	return nil
}

func (s *Server) patchOrganizationDefaults(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.AuthorizeOrganizationAdmin(); err != nil {
		return err
	}
	var patch map[string]json.RawMessage
	if err := decode(r, &patch); err != nil {
		return err
	}
	if len(patch) == 0 {
		return registry.ErrInvalid
	}
	var values registry.OrganizationDefaults
	var newMachinesOnly bool
	for k, raw := range patch {
		var field any
		switch k {
		case "cpu_count":
			field = &values.CPUCount
		case "memory_mib":
			field = &values.MemoryMiB
		case "backup_schedule":
			var spec *backups.MachineScheduleSpec
			if err := json.Unmarshal(raw, &spec); err != nil {
				return registry.ErrInvalid
			}
			if spec != nil {
				if err := spec.Normalize(); err != nil {
					return err
				}
				if _, err := spec.Next(time.Now()); err != nil {
					return err
				}
				values.BackupSchedule = lifecycle.JSON(spec)
			}
			continue
		case "keep_snapshot_versions":
			field = &values.KeepSnapshotVersions
		case "idle_ignore_outbound":
			field = &values.IdleIgnoreOutbound
		case "bot_protection":
			field = &values.BotProtection
		case "new_machines_only":
			field = &newMachinesOnly
		default:
			return registry.ErrInvalid
		}
		if err := json.Unmarshal(raw, field); err != nil {
			return registry.ErrInvalid
		}
	}
	if values.CPUCount != nil && *values.CPUCount == 0 || values.MemoryMiB != nil && *values.MemoryMiB == 0 ||
		values.KeepSnapshotVersions != nil && (*values.KeepSnapshotVersions < 1 || *values.KeepSnapshotVersions > 10) {
		return registry.ErrInvalid
	}
	if mode := values.BotProtection; mode != nil {
		if !(registry.DefaultHTTPSPolicy{BotProtection: *mode}).Valid() {
			return registry.ErrInvalid
		}
		if *mode != "off" && (s.ingress.botVerifier == nil || s.Config.Gateway.AppsDomain == "") {
			return &lifecycle.Failure{Code: "CAPABILITY_NOT_VERIFIED", Message: "the default HTTPS bot verifier is not configured"}
		}
	}
	return s.mutate(w, r, p, patch, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if err := organizationRoleInTx(ctx, tx, p, false); err != nil {
			return registry.MutationResult{}, err
		}
		org := p.OrganizationID
		current, err := registry.OrganizationDefaultsTx(ctx, tx, org)
		if err != nil {
			return registry.MutationResult{}, err
		}
		if _, ok := patch["cpu_count"]; ok {
			current.CPUCount = values.CPUCount
		}
		if _, ok := patch["memory_mib"]; ok {
			current.MemoryMiB = values.MemoryMiB
		}
		if _, ok := patch["backup_schedule"]; ok {
			if string(current.BackupSchedule) != string(values.BackupSchedule) {
				if err := setInheritedBackupSchedules(ctx, tx, org, values.BackupSchedule); err != nil {
					return registry.MutationResult{}, err
				}
			}
			current.BackupSchedule = values.BackupSchedule
		}
		if _, ok := patch["keep_snapshot_versions"]; ok {
			current.KeepSnapshotVersions = values.KeepSnapshotVersions
		}
		if _, ok := patch["idle_ignore_outbound"]; ok {
			if err := s.setOrganizationOutboundDefault(ctx, tx, org, values.IdleIgnoreOutbound); err != nil {
				return registry.MutationResult{}, err
			}
			current.IdleIgnoreOutbound = values.IdleIgnoreOutbound
		}
		if _, ok := patch["bot_protection"]; ok {
			if !newMachinesOnly {
				mode := defaultIngressSettings().BotProtection
				if values.BotProtection != nil {
					mode = *values.BotProtection
				}
				if err := applyOrganizationBotMode(ctx, tx, org, p.ID, mode); err != nil {
					return registry.MutationResult{}, err
				}
			}
			current.BotProtection = values.BotProtection
		}
		err = registry.SaveOrganizationDefaults(ctx, tx, org, current)
		return registry.MutationResult{Response: lifecycle.JSON(current)}, err
	})
}

func (s *Server) setOrganizationOutboundDefault(ctx context.Context, tx *sql.Tx, org string, ignore *bool) error {
	var protect bool
	if ignore != nil {
		protect = !*ignore
	} else {
		settings, err := s.readSettings(ctx, tx)
		if err != nil {
			return err
		}
		policy, err := rt.DefaultLifecyclePolicy().WithPatch(settings.Lifecycle)
		if err != nil {
			return err
		}
		protect = policy.Activity.Outbound
	}
	_, err := tx.ExecContext(ctx, `UPDATE machine_lifecycle_policies
		SET desired_revision=desired_revision+1, desired_json=json_set(desired_json,'$.activity.protect_outbound_connections',json(?)), last_error=NULL
		WHERE machine_id IN (SELECT own.machine_id FROM machine_ownership own JOIN machines m ON m.id=own.machine_id
		                     WHERE own.organization_id=? AND m.deleted_at IS NULL)
		AND json_type(overrides_json,'$.activity.protect_outbound_connections') IS NULL
		AND json_extract(desired_json,'$.activity.protect_outbound_connections') != ?`, string(lifecycle.JSON(protect)), org, protect)
	return err
}

func applyOrganizationBotMode(ctx context.Context, tx *sql.Tx, org, principal, mode string) error {
	defaults := defaultIngressSettings()
	_, err := tx.ExecContext(ctx, `INSERT INTO machine_ingress
		(machine_id,revision,https_mode,https_port,https_protocol,ssh_enabled,ssh_revision,bot_protection,https_public)
		SELECT m.id,?,?,?,?,?,?,?,? FROM machine_ownership own
		JOIN machines m ON m.id=own.machine_id
		LEFT JOIN machine_ingress ingress ON ingress.machine_id=m.id
		WHERE own.organization_id=? AND m.deleted_at IS NULL AND (own.visibility='shared' OR own.owner_principal_id=?)
		AND COALESCE(ingress.bot_protection,?)<>?
		AND NOT EXISTS(SELECT 1 FROM machine_bot_protection_overrides WHERE machine_id=m.id)
		ON CONFLICT(machine_id) DO UPDATE SET bot_protection=excluded.bot_protection,revision=machine_ingress.revision+1`,
		defaults.Revision+1, defaults.Mode, defaults.Port, defaults.Protocol, defaults.SSHEnabled,
		defaults.SSHRevision, mode, defaults.HTTPSPublic, org, principal, defaults.BotProtection, mode)
	return err
}
