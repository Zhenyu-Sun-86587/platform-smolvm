package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
)

const (
	guestAccessLifetime    = 30 * 24 * time.Hour
	guestAccessMaxChildren = 4
)

var guestAccessActions = [...]string{
	GuestCreate, GuestFork, GuestList, GuestRead, GuestExec, GuestTask, GuestFiles, GuestDelete, GuestAgentSession,
}

type GuestAccess struct {
	Enabled          bool       `json:"enabled"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	MaximumChildren  int64      `json:"max_children,omitempty"`
	RemainingCreates *int64     `json:"remaining_creates,omitempty"`
}

type guestAccessQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Service) MachineGuestAccess(ctx context.Context, owner Principal, machine string) (GuestAccess, error) {
	db := s.store.ReadDB()
	if err := requireManagedGuestOwner(ctx, db, owner, machine); err != nil {
		return GuestAccess{}, err
	}
	status, _, err := machineGuestAccess(ctx, db, owner.ID, machine, time.Now())
	return status, err
}

func machineGuestAccess(ctx context.Context, db guestAccessQueryer, owner, machine string, now time.Time) (GuestAccess, *GuestCreateProfile, error) {
	var actions, expiry, remaining int64
	var raw string
	err := db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT CASE WHEN g.action<>'automation.run' THEN g.action END),COALESCE(MIN(g.expires_at),0),
		COALESCE(MAX(CASE WHEN g.action='machine.create' THEN g.maximum_uses-g.used_count END),0),
		COALESCE(MAX(CASE WHEN g.action='machine.create' THEN g.limits_json END),'{}')
		FROM machines m LEFT JOIN guest_identities i ON i.machine_id=m.id AND i.owner_principal_id=?
		LEFT JOIN guest_grants g ON g.source_machine_id=i.machine_id AND g.managed_access=1
			AND g.revoked_at IS NULL AND g.expires_at>?
		WHERE m.id=? AND m.deleted_at IS NULL GROUP BY m.id`, owner, now.UnixMilli(), machine).Scan(&actions, &expiry, &remaining, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return GuestAccess{}, nil, registry.ErrNotFound
	}
	if err != nil || actions != int64(len(guestAccessActions)) {
		return GuestAccess{}, nil, err
	}
	var limits GuestLimits
	if err := json.Unmarshal([]byte(raw), &limits); err != nil {
		return GuestAccess{}, nil, err
	}
	expiresAt := time.UnixMilli(expiry).UTC()
	return GuestAccess{Enabled: true, ExpiresAt: &expiresAt, MaximumChildren: limits.MaximumChildren, RemainingCreates: &remaining}, limits.Create, nil
}

// SetMachineGuestAccessTx applies the bundled permissions inside either the
// original create transaction or an owner mutation. A nil profile revokes them.
func (s *Service) SetMachineGuestAccessTx(ctx context.Context, tx *sql.Tx, owner Principal,
	machine string, profile *GuestCreateProfile, defaultOnCreate bool) (GuestAccess, error) {
	if err := requireManagedGuestOwner(ctx, tx, owner, machine); err != nil {
		if defaultOnCreate && errors.Is(err, ErrForbidden) {
			return GuestAccess{}, nil
		}
		return GuestAccess{}, err
	}
	now := time.Now()
	status, existing, err := machineGuestAccess(ctx, tx, owner.ID, machine, now)
	if err != nil {
		return GuestAccess{}, err
	}
	if profile != nil && existing != nil && *existing == *profile {
		return status, nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE guest_grants SET revoked_at=?,revision=revision+1
		WHERE source_machine_id=? AND managed_access=1 AND revoked_at IS NULL`, now.UnixMilli(), machine)
	if err != nil {
		return GuestAccess{}, err
	}
	revoked, err := result.RowsAffected()
	if err != nil {
		return GuestAccess{}, err
	}
	if revoked != 0 {
		if err := registry.AppendEvent(ctx, tx, "auth", machine, "", map[string]string{"action": "guest_access_revoked"}, true); err != nil {
			return GuestAccess{}, err
		}
	}
	if profile == nil {
		return GuestAccess{}, nil
	}
	const maximumCreates = 128
	expiresAt := now.Add(guestAccessLifetime).UTC().Truncate(time.Millisecond)
	for _, action := range guestAccessActions {
		grant := GuestGrantSpec{SourceMachineID: machine, Action: action, Automatic: true,
			Scope: GuestScopeCreated, ExpiresAt: expiresAt, MaximumUses: 8192}
		switch action {
		case GuestCreate:
			grant.Scope = GuestScopeTarget
			grant.MaximumUses = maximumCreates
			grant.Limits = GuestLimits{MaximumChildren: guestAccessMaxChildren,
				MaximumMemoryMiB: guestAccessMaxChildren * int64(profile.MemoryMiB), Create: profile}
		case GuestFork:
			grant.MaximumUses = maximumCreates
			// The Create size policy does not change the bundled Fork budget.
			grant.Limits = GuestLimits{MaximumChildren: guestAccessMaxChildren, MaximumMemoryMiB: guestAccessMaxChildren * 2048}
		}
		if _, err := s.createGuestGrantTx(ctx, tx, owner, grant, true); err != nil {
			return GuestAccess{}, err
		}
	}
	var apps bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machine_specs
		WHERE machine_id=? AND json_type(current_json,'$.connections')='object')`, machine).Scan(&apps)
	if err != nil {
		return GuestAccess{}, err
	}
	if apps {
		grant := GuestGrantSpec{SourceMachineID: machine, Action: GuestAutomation, Automatic: true, Scope: GuestScopeSelf,
			ExpiresAt: expiresAt, MaximumUses: 8192}
		if _, err := s.createGuestGrantTx(ctx, tx, owner, grant, true); err != nil {
			return GuestAccess{}, err
		}
	}
	remaining := int64(maximumCreates)
	return GuestAccess{Enabled: true, ExpiresAt: &expiresAt, MaximumChildren: guestAccessMaxChildren, RemainingCreates: &remaining}, nil
}

func requireManagedGuestOwner(ctx context.Context, db guestAccessQueryer, p Principal, machine string) error {
	if p.OrganizationID == "" {
		return requireGrantOwner(ctx, db, p)
	}
	if !p.allowsScope(ActionManage, machine) || p.OrganizationKey {
		return ErrForbidden
	}
	var allowed bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machine_ownership own
		JOIN organization_members member ON member.organization_id=own.organization_id AND member.principal_id=own.owner_principal_id
		WHERE own.machine_id=? AND own.organization_id=? AND own.owner_principal_id=?)`, machine, p.OrganizationID, p.ID).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}
