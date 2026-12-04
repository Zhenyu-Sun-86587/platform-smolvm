package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/snapshots"
)

type teamDefaultSnapshot struct {
	Name string `json:"snapshot_name"`
}

func (s *Server) organizationTeamDefaultRoutes() {
	s.organizationRoute("GET /v1/organizations/{organization}/team-default-snapshots", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := readOrganization(p); err != nil {
			return err
		}
		type choice struct {
			Team     string `json:"team_id"`
			Label    string `json:"team_name"`
			Snapshot string `json:"snapshot_name"`
		}
		rows, err := s.DB.ReadDB().QueryContext(r.Context(), `SELECT t.id,t.name,d.snapshot_name
			FROM organization_team_default_snapshots d JOIN organization_teams t ON t.id=d.team_id
			JOIN organization_team_members m ON m.team_id=t.id AND m.principal_id=?
			JOIN snapshot_names n ON n.organization_id=d.organization_id AND n.name=d.snapshot_name
			JOIN snapshot_version_saves v ON v.snapshot_id=n.ready_snapshot_id AND v.shared=1
			JOIN snapshots s ON s.id=v.snapshot_id AND s.state='ready'
			WHERE d.organization_id=? ORDER BY t.name,t.id`, p.ID, p.OrganizationID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var choices []choice
		for rows.Next() {
			var v choice
			if err := rows.Scan(&v.Team, &v.Label, &v.Snapshot); err != nil {
				return err
			}
			choices = append(choices, v)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return list(w, r, choices, func(v choice) string { return v.Team })
	})
	const route = "/v1/organizations/{organization}/teams/{team}/default-snapshot"
	s.organizationRoute("GET "+route, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := readOrganization(p); err != nil {
			return err
		}
		id := r.PathValue("team")
		var result teamDefaultSnapshot
		q := s.DB.ReadDB()
		err := q.QueryRowContext(r.Context(), `SELECT COALESCE(d.snapshot_name,'') FROM organization_teams t
			LEFT JOIN organization_team_default_snapshots d ON d.team_id=t.id
			WHERE t.organization_id=? AND t.id=? AND (? OR EXISTS (
				SELECT 1 FROM organization_team_members m WHERE m.team_id=t.id AND m.principal_id=?))`,
			p.OrganizationID, id, p.AuthorizeOrganizationAdmin() == nil, p.ID).Scan(&result.Name)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, result)
	})
	s.organizationRoute("PUT "+route, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionManage, ""); err != nil {
			return err
		}
		var v teamDefaultSnapshot
		if err := decode(r, &v); err != nil {
			return err
		}
		if v.Name != "" && !snapshots.ValidName(v.Name) {
			return registry.ErrInvalid
		}
		return s.mutate(w, r, p, v, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			team := r.PathValue("team")
			role, err := registry.OrganizationRoleTx(ctx, tx, p.OrganizationID, p.ID)
			if err != nil {
				return registry.MutationResult{}, err
			}
			var memberRole string
			err = tx.QueryRowContext(ctx, `SELECT COALESCE(m.role,'') FROM organization_teams t
				LEFT JOIN organization_team_members m ON m.team_id=t.id AND m.principal_id=?
				WHERE t.organization_id=? AND t.id=?`, p.ID, p.OrganizationID, team).Scan(&memberRole)
			if err != nil {
				return registry.MutationResult{}, err
			}
			if role != registry.OrganizationOwner && role != registry.OrganizationAdmin && memberRole != "admin" {
				return registry.MutationResult{}, auth.ErrForbidden
			}
			if v.Name == "" {
				_, err = tx.ExecContext(ctx, "DELETE FROM organization_team_default_snapshots WHERE organization_id=? AND team_id=?", p.OrganizationID, team)
				return registry.MutationResult{Response: lifecycle.JSON(v)}, err
			}
			item, err := snapshots.ResolveVersion(ctx, tx, p.OrganizationID, v.Name, "")
			if err != nil {
				return registry.MutationResult{}, err
			}
			if err := s.authorizeSnapshot(p, item, auth.ActionRead); err != nil {
				return registry.MutationResult{}, err
			}
			if !item.Shared {
				return registry.MutationResult{}, &lifecycle.Failure{Code: "TEAM_SNAPSHOT_MUST_BE_SHARED", Message: "select a shared snapshot in this organization"}
			}
			if err := item.RequireLocal(); err != nil {
				return registry.MutationResult{}, snapshotUseError(err)
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO organization_team_default_snapshots(team_id,organization_id,snapshot_name)
				VALUES(?,?,?) ON CONFLICT(team_id) DO UPDATE SET snapshot_name=excluded.snapshot_name`, team, p.OrganizationID, v.Name)
			return registry.MutationResult{Response: lifecycle.JSON(v)}, err
		})
	})
}

func resolveTeamDefaultSnapshot(ctx context.Context, tx *sql.Tx, organization, principal, team string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT d.snapshot_name
		FROM organization_team_default_snapshots d JOIN organization_team_members m ON m.team_id=d.team_id
		WHERE d.organization_id=? AND m.principal_id=? AND (?='' OR d.team_id=?) LIMIT 2`, organization, principal, team, team)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", err
		}
		return "", &lifecycle.Failure{Code: "TEAM_DEFAULT_SNAPSHOT_MISSING", Message: "select a template or snapshot, or configure the team's default snapshot"}
	}
	var name string
	if err := rows.Scan(&name); err != nil {
		return "", err
	}
	if rows.Next() {
		return "", &lifecycle.Failure{Code: "TEAM_DEFAULT_SNAPSHOT_AMBIGUOUS", Message: "choose a team or an explicit snapshot"}
	}
	return name, rows.Err()
}

func (s *Server) createFromOrganizationSnapshot(w http.ResponseWriter, r *http.Request, p auth.Principal, input machineSpecCreateRequest) error {
	if !validChildName(input.Name) || input.TemplateID != "" || input.Resources.CPUs != 0 || input.Resources.Memory != 0 ||
		input.Resources.Storage != 0 || input.Resources.Overlay != 0 || input.Placement != nil || input.RuntimeInstanceID != "" ||
		input.BootMode != "" || input.MemoryForkProfile != "" || input.LiveComputeGrowth || input.ColdStart ||
		input.Network != nil || input.Environment != nil || input.LifecyclePolicy != nil || input.IdlePolicy != nil ||
		len(input.VolumeAttachments) != 0 || input.GuestAccess != nil || input.OwnerPrincipalID != "" || input.Visibility != "" || p.Scope.MachineID != "" {
		return registry.ErrInvalid
	}
	if p.OrganizationID == "" {
		return auth.ErrForbidden
	}
	v := copyRequest{Name: input.Name, FromSnapshot: input.FromSnapshot, Spec: input.ProductSpec, Isolated: input.Isolated}
	req := registry.AcceptRequest{Kind: "restore", Name: input.Name, Heavy: true, OrganizationID: p.OrganizationID}
	req.ResolveSnapshotRestore = func(ctx context.Context, tx *sql.Tx) (registry.SnapshotRestore, error) {
		alias, version := "", ""
		var err error
		teamDefault := input.FromSnapshot == ""
		if teamDefault {
			alias, err = resolveTeamDefaultSnapshot(ctx, tx, p.OrganizationID, p.ID, input.TeamID)
		} else {
			alias, version, err = snapshots.SnapshotSelector(input.FromSnapshot, "", "")
		}
		if err != nil {
			return registry.SnapshotRestore{}, err
		}
		item, err := snapshots.ResolveVersion(ctx, tx, p.OrganizationID, alias, version)
		if err != nil {
			return registry.SnapshotRestore{}, err
		}
		if teamDefault && !item.Shared {
			return registry.SnapshotRestore{}, registry.ErrNotFound
		}
		return s.prepareVersionRestore(ctx, p, v, item)
	}
	req.OnAccepted = func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
		var fixed copyRequest
		if err := json.Unmarshal(op.Request, &fixed); err != nil {
			return err
		}
		return snapshots.PinLocal(ctx, tx, fixed.SnapshotID, op.ID)
	}
	if err := s.accept(w, r, p, input, req); err != nil {
		var archived *archivedRestore
		if errors.As(err, &archived) {
			return s.startRestoreRetrieval(r, p, err)
		}
		return err
	}
	return nil
}
