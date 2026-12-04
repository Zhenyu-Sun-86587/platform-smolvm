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

type organizationMember struct {
	PrincipalID string `json:"principal_id"`
	Username    string `json:"username"`
	Role        string `json:"role"`
}

func (s *Server) organizationRoute(path string, h handler) {
	s.route(path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		org := r.PathValue("organization")
		if org != "" {
			// The resource path explicitly chooses the organization for this call.
			r = r.Clone(r.Context())
			r.Header.Set(OrganizationHeader, org)
			var err error
			p, err = s.currentOrganization(r, p)
			if err != nil {
				return err
			}
		}
		if p.OrganizationID == "" {
			return auth.ErrForbidden
		}
		return h(w, r, p)
	})
}

func (s *Server) organizationRoutes() {
	const root = "/v1/organizations"
	const org = root + "/{organization}"
	s.route("GET "+root, s.listOrganizations)
	s.route("POST "+root, s.createOrganization)
	s.route("PUT "+root+"/current", s.selectOrganization)
	s.organizationRoute("PATCH "+org, s.renameOrganization)
	s.organizationRoute("GET "+org+"/members", s.listOrganizationMembers)
	s.organizationRoute("PATCH "+org+"/members/{member}", s.changeOrganizationMember)
	s.organizationRoute("DELETE "+org+"/members/{member}", s.changeOrganizationMember)
	s.organizationRoute("GET "+org+"/invitations", s.listOrganizationInvitations)
	s.organizationRoute("POST "+org+"/invitations", s.createOrganizationInvitation)
	s.organizationRoute("DELETE "+org+"/invitations/{invitation}", s.revokeOrganizationInvitation)
	s.mux.HandleFunc("POST /v1/auth/organization-invitations/accept", func(w http.ResponseWriter, r *http.Request) {
		if err := s.acceptOrganizationInvitation(w, r); err != nil {
			fail(w, r, err)
		}
	})
}

func (s *Server) listOrganizations(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionRead, ""); err != nil {
		return err
	}
	orgs, err := s.DB.ListOrganizations(r.Context(), p.ID)
	if err != nil {
		return err
	}
	w.Header().Set(OrganizationHeader, p.OrganizationID)
	return list(w, r, orgs, func(org registry.Organization) string { return org.ID })
}

func (s *Server) createOrganization(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	var input struct {
		Name string `json:"name"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		org, err := registry.CreateOrganizationTx(ctx, tx, strings.TrimSpace(input.Name), p.ID)
		return registry.MutationResult{Response: lifecycle.JSON(org)}, err
	})
}

func (s *Server) selectOrganization(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionRead, ""); err != nil {
		return err
	}
	var input struct {
		ID string `json:"organization_id"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	if input.ID == "" || p.CredentialID == "" {
		return registry.ErrInvalid
	}
	// Selecting the same organization a second time is safe. Each credential
	// has its own selection, including each browser session.
	err := s.DB.Write(r.Context(), func(tx *sql.Tx) error {
		if _, err := registry.OrganizationRoleTx(r.Context(), tx, input.ID, p.ID); err != nil {
			if errors.Is(err, registry.ErrNotFound) {
				return auth.ErrForbidden
			}
			return err
		}
		_, err := tx.ExecContext(r.Context(), `INSERT INTO credential_organization_selections(credential_id,organization_id)
			VALUES(?,?) ON CONFLICT(credential_id) DO UPDATE SET organization_id=excluded.organization_id`, p.CredentialID, input.ID)
		return err
	})
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, input)
}

func (s *Server) renameOrganization(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var input struct {
		Name string `json:"name"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	input.Name = strings.TrimSpace(input.Name)
	if len(input.Name) == 0 || len(input.Name) > 128 || strings.ContainsAny(input.Name, "\x00\r\n") {
		return registry.ErrInvalid
	}
	return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if _, err := auth.OrganizationAdminTx(ctx, tx, p); err != nil {
			return registry.MutationResult{}, err
		}
		_, err := tx.ExecContext(ctx, `UPDATE organizations SET name=? WHERE id=?`, input.Name, p.OrganizationID)
		return registry.MutationResult{Response: lifecycle.JSON(map[string]string{"organization_id": p.OrganizationID, "name": input.Name})}, err
	})
}

func (s *Server) listOrganizationMembers(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionRead, ""); err != nil {
		return err
	}
	rows, err := s.DB.ReadDB().QueryContext(r.Context(), `SELECT p.id,p.username,m.role
		FROM organization_members m JOIN principals p ON p.id=m.principal_id WHERE m.organization_id=? ORDER BY p.username,p.id`,
		p.OrganizationID)
	if err != nil {
		return err
	}
	defer rows.Close()
	members := []organizationMember{}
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

func (s *Server) changeOrganizationMember(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var input struct {
		Role string `json:"role,omitempty"`
	}
	remove := r.Method == http.MethodDelete
	if !remove {
		if err := decode(r, &input); err != nil {
			return err
		}
		if input.Role != registry.OrganizationAdmin && input.Role != registry.OrganizationMember {
			return registry.ErrInvalid
		}
	}
	member := r.PathValue("member")
	return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		role, err := auth.OrganizationAdminTx(ctx, tx, p)
		if err != nil {
			return registry.MutationResult{}, err
		}
		current, err := registry.OrganizationRoleTx(ctx, tx, p.OrganizationID, member)
		if err != nil {
			return registry.MutationResult{}, err
		}
		if current == registry.OrganizationOwner ||
			(role != registry.OrganizationOwner && (current == registry.OrganizationAdmin || input.Role == registry.OrganizationAdmin)) {
			return registry.MutationResult{}, auth.ErrForbidden
		}
		if !remove {
			_, err = tx.ExecContext(ctx, `UPDATE organization_members SET role=? WHERE organization_id=? AND principal_id=?`,
				input.Role, p.OrganizationID, member)
		} else {
			if _, err = tx.ExecContext(ctx, `DELETE FROM organization_team_members WHERE principal_id=? AND team_id IN (
				SELECT id FROM organization_teams WHERE organization_id=?)`, member, p.OrganizationID); err != nil {
				return registry.MutationResult{}, err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM credential_organization_selections WHERE organization_id=? AND credential_id IN (
				SELECT id FROM credentials WHERE principal_id=?)`, p.OrganizationID, member); err != nil {
				return registry.MutationResult{}, err
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM organization_members WHERE organization_id=? AND principal_id=?`, p.OrganizationID, member)
		}
		if err != nil {
			return registry.MutationResult{}, err
		}
		err = registry.AppendEvent(ctx, tx, "auth", "", "", map[string]string{
			"action": "organization_membership_changed", "organization_id": p.OrganizationID, "principal_id": member,
		}, true)
		return registry.MutationResult{Response: lifecycle.JSON(map[string]any{"principal_id": member, "role": input.Role, "removed": remove})}, err
	})
}

func (s *Server) listOrganizationInvitations(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	invitations, err := s.Auth.ListOrganizationInvitations(r.Context(), p)
	if err != nil {
		return err
	}
	return list(w, r, invitations, func(inv auth.OrganizationInvitation) string { return inv.ID })
}

func (s *Server) createOrganizationInvitation(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var input struct {
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	if input.Role == "" {
		input.Role = registry.OrganizationMember
	}
	type response struct {
		auth.OrganizationInvitation
		Token string `json:"token,omitempty"`
	}
	return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		inv, token, err := s.Auth.CreateOrganizationInvitationTx(ctx, tx, p, input.Username, input.Role)
		return registry.MutationResult{Response: lifecycle.JSON(response{inv, token}), RetryResponse: lifecycle.JSON(inv)}, err
	})
}

func (s *Server) revokeOrganizationInvitation(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	return s.mutate(w, r, p, struct{}{}, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		err := s.Auth.RevokeOrganizationInvitationTx(ctx, tx, p, r.PathValue("invitation"))
		return registry.MutationResult{Response: lifecycle.JSON(map[string]bool{"revoked": true})}, err
	})
}

func (s *Server) acceptOrganizationInvitation(w http.ResponseWriter, r *http.Request) error {
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.Config.API.PublicOrigin {
		return auth.ErrForbidden
	}
	select {
	case s.loginSlots <- struct{}{}:
		defer func() { <-s.loginSlots }()
	default:
		return errEnrollmentBusy
	}
	var input struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := enrollmentJSON(w, r, &input, 4096); err != nil {
		return err
	}
	org, err := s.Auth.AcceptOrganizationInvitation(r.Context(), input.Token, input.Password)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, map[string]string{"organization_id": org})
}

func memberCanSeeOrgMachine(ctx context.Context, tx *sql.Tx, p auth.Principal, machineID string) error {
	owner, err := registry.MachineOwnershipTx(ctx, tx, machineID)
	if err != nil {
		return err
	}
	if p.OrganizationKey {
		if owner.VisibleTo(p.OrganizationID, "") {
			return nil
		}
		return registry.ErrNotFound
	}
	if !owner.VisibleTo(p.OrganizationID, p.ID) {
		return registry.ErrNotFound
	}
	if _, err := registry.OrganizationRoleTx(ctx, tx, p.OrganizationID, p.ID); err != nil {
		return err
	}
	return nil
}

func organizationNow() int64 { return time.Now().UnixMilli() }
