package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

type organizationTeam struct {
	ID   string `json:"team_id"`
	Name string `json:"name"`
	Role string `json:"role,omitempty"`
}

func (s *Server) organizationTeamRoutes() {
	const teams = "/v1/organizations/{organization}/teams"
	s.organizationRoute("GET "+teams, s.listOrganizationTeams)
	s.organizationRoute("POST "+teams, s.changeOrganizationTeam)
	s.organizationRoute("GET "+teams+"/{team}", s.getOrganizationTeam)
	s.organizationRoute("PATCH "+teams+"/{team}", s.changeOrganizationTeam)
	s.organizationRoute("DELETE "+teams+"/{team}", s.changeOrganizationTeam)
	s.organizationRoute("GET "+teams+"/{team}/members", s.listOrganizationTeamMembers)
	s.organizationRoute("PUT "+teams+"/{team}/members/{member}", s.changeOrganizationTeamMember)
	s.organizationRoute("DELETE "+teams+"/{team}/members/{member}", s.changeOrganizationTeamMember)
}

type organizationTeamQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func lookupOrganizationTeam(ctx context.Context, q organizationTeamQueryer, p auth.Principal, id string) (organizationTeam, error) {
	var t organizationTeam
	err := q.QueryRowContext(ctx, `SELECT t.id,t.name,COALESCE(m.role,'') FROM organization_teams t
		LEFT JOIN organization_team_members m ON m.team_id=t.id AND m.principal_id=?
		WHERE t.id=? AND t.organization_id=?`, p.ID, id, p.OrganizationID).Scan(&t.ID, &t.Name, &t.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return t, registry.ErrNotFound
	}
	return t, err
}

func (s *Server) listOrganizationTeams(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionRead, ""); err != nil {
		return err
	}
	orgAdmin := p.OrganizationRole == registry.OrganizationOwner || p.OrganizationRole == registry.OrganizationAdmin
	rows, err := s.DB.ReadDB().QueryContext(r.Context(), `SELECT t.id,t.name,COALESCE(m.role,'')
		FROM organization_teams t LEFT JOIN organization_team_members m ON m.team_id=t.id AND m.principal_id=?
		WHERE t.organization_id=? AND (? OR m.principal_id IS NOT NULL) ORDER BY t.name,t.id`, p.ID, p.OrganizationID, orgAdmin)
	if err != nil {
		return err
	}
	defer rows.Close()
	var teams []organizationTeam
	for rows.Next() {
		var t organizationTeam
		if err := rows.Scan(&t.ID, &t.Name, &t.Role); err != nil {
			return err
		}
		teams = append(teams, t)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return list(w, r, teams, func(t organizationTeam) string { return t.ID })
}

func (s *Server) visibleOrganizationTeam(r *http.Request, p auth.Principal) (organizationTeam, error) {
	if err := p.Authorize(auth.ActionRead, ""); err != nil {
		return organizationTeam{}, err
	}
	t, err := lookupOrganizationTeam(r.Context(), s.DB.ReadDB(), p, r.PathValue("team"))
	if err == nil && t.Role == "" && p.OrganizationRole == registry.OrganizationMember {
		return t, registry.ErrNotFound
	}
	return t, err
}

func (s *Server) getOrganizationTeam(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	t, err := s.visibleOrganizationTeam(r, p)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, t)
}

func (s *Server) changeOrganizationTeam(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.AuthorizeOrganizationAdmin(); err != nil {
		return err
	}
	var input struct {
		Name string `json:"name,omitempty"`
	}
	if r.Method != http.MethodDelete {
		if err := decode(r, &input); err != nil {
			return err
		}
		input.Name = strings.TrimSpace(input.Name)
		if len(input.Name) == 0 || len(input.Name) > 128 || strings.ContainsAny(input.Name, "\x00\r\n") {
			return registry.ErrInvalid
		}
	}
	return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if _, err := auth.OrganizationAdminTx(ctx, tx, p); err != nil {
			return registry.MutationResult{}, err
		}
		t := organizationTeam{ID: r.PathValue("team"), Name: input.Name}
		if t.ID != "" {
			if _, err := lookupOrganizationTeam(ctx, tx, p, t.ID); err != nil {
				return registry.MutationResult{}, err
			}
		}
		var err error
		switch r.Method {
		case http.MethodPost:
			t.ID, err = registry.NewID("team_")
			if err == nil {
				_, err = tx.ExecContext(ctx, `INSERT INTO organization_teams(id,organization_id,name,created_at) 
					VALUES(?,?,?,?) ON CONFLICT(organization_id,name) DO NOTHING`, t.ID, p.OrganizationID, t.Name, time.Now().UnixMilli())
				if err == nil {
					var found bool
					err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organization_teams WHERE id=?)`, t.ID).Scan(&found)
					if err == nil && !found {
						err = registry.ErrConflict
					}
				}
			}
		case http.MethodPatch:
			var res sql.Result
			res, err = tx.ExecContext(ctx, `UPDATE OR IGNORE organization_teams SET name=? WHERE id=?`, t.Name, t.ID)
			if err == nil {
				var n int64
				n, err = res.RowsAffected()
				if err == nil && n != 1 {
					err = registry.ErrConflict
				}
			}
		case http.MethodDelete:
			_, err = tx.ExecContext(ctx, `DELETE FROM organization_teams WHERE id=?`, t.ID)
		}
		return registry.MutationResult{Response: lifecycle.JSON(t)}, err
	})
}

func (s *Server) listOrganizationTeamMembers(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	t, err := s.visibleOrganizationTeam(r, p)
	if err != nil {
		return err
	}
	rows, err := s.DB.ReadDB().QueryContext(r.Context(), `SELECT p.id,p.username,m.role
		FROM organization_team_members m JOIN principals p ON p.id=m.principal_id WHERE m.team_id=? ORDER BY p.username,p.id`, t.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var members []organizationMember
	for rows.Next() {
		var m organizationMember
		if err := rows.Scan(&m.PrincipalID, &m.Username, &m.Role); err != nil {
			return err
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return list(w, r, members, func(m organizationMember) string { return m.PrincipalID })
}

func (s *Server) changeOrganizationTeamMember(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	remove := r.Method == http.MethodDelete
	var input struct {
		Role string `json:"role,omitempty"`
	}
	if !remove {
		if err := decode(r, &input); err != nil {
			return err
		}
		if input.Role != registry.OrganizationAdmin && input.Role != registry.OrganizationMember {
			return registry.ErrInvalid
		}
	}
	return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		t, err := lookupOrganizationTeam(ctx, tx, p, r.PathValue("team"))
		if err != nil {
			return registry.MutationResult{}, err
		}
		orgRole, err := registry.OrganizationRoleTx(ctx, tx, p.OrganizationID, p.ID)
		if err != nil {
			return registry.MutationResult{}, err
		}
		if orgRole == registry.OrganizationMember && t.Role != registry.OrganizationAdmin {
			return registry.MutationResult{}, auth.ErrForbidden
		}
		member := r.PathValue("member")
		if _, err := registry.OrganizationRoleTx(ctx, tx, p.OrganizationID, member); err != nil {
			if errors.Is(err, registry.ErrNotFound) {
				return registry.MutationResult{}, auth.ErrForbidden
			}
			return registry.MutationResult{}, err
		}
		if remove {
			_, err = tx.ExecContext(ctx, `DELETE FROM organization_team_members WHERE team_id=? AND principal_id=?`, t.ID, member)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO organization_team_members(team_id,principal_id,role,created_at) VALUES(?,?,?,?)
				ON CONFLICT(team_id,principal_id) DO UPDATE SET role=excluded.role`, t.ID, member, input.Role, time.Now().UnixMilli())
		}
		return registry.MutationResult{Response: lifecycle.JSON(map[string]any{"team_id": t.ID, "principal_id": member, "role": input.Role, "removed": remove})}, err
	})
}
