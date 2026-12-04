package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

var ErrGuestQuota = errors.New("Guest grant quota exceeded")

func (s *Service) AuthenticateGuest(ctx context.Context, peer AttestedGuestContext, secret, action, target string) (GuestPrincipal, error) {
	return verifyGuestGrant(ctx, s.store.ReadDB(), peer, secret, action, target)
}

func (s *Service) AuthenticateGuestCredential(ctx context.Context, peer AttestedGuestContext, secret string) (GuestPrincipal, error) {
	return verifyGuestCredential(ctx, s.store.ReadDB(), peer, secret)
}

func (p GuestPrincipal) Limits() (GuestLimits, error) {
	var limits GuestLimits
	err := json.Unmarshal([]byte(p.LimitsJSON), &limits)
	return limits, err
}

func consumeGuestUse(ctx context.Context, tx *sql.Tx, p GuestPrincipal) error {
	updated, err := tx.ExecContext(ctx, `UPDATE guest_grants SET used_count=used_count+1
		WHERE id=? AND used_count<maximum_uses`, p.GrantID)
	if err != nil {
		return err
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrGuestQuota, err)
	}
	return nil
}

func guestConcurrency(ctx context.Context, tx *sql.Tx, p GuestPrincipal) error {
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `DELETE FROM guest_call_leases WHERE expires_at<=?`, now); err != nil {
		return err
	}
	var active int64
	err := tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM guest_call_leases l JOIN guest_grants g ON g.id=l.grant_id
		 JOIN guest_identities i ON i.machine_id=g.source_machine_id WHERE i.principal_id=?) +
		(SELECT COUNT(*) FROM guest_operation_authority a JOIN operations o ON o.id=a.operation_id
		 WHERE o.principal_id=? AND o.state IN ('queued','dispatching','observing','recovery_required'))`, p.ID, p.ID).Scan(&active)
	if err != nil {
		return err
	}
	if active >= p.MaximumConcurrent {
		return ErrGuestQuota
	}
	return nil
}

// BeginGuestCall reserves one concurrent authorized request and charges its use.
// Only the grant and lease IDs enter the database.
func (s *Service) BeginGuestCall(ctx context.Context, peer AttestedGuestContext, secret, action, target string,
	ttl time.Duration, requestsPerMinute int, accept func(*sql.Tx, GuestPrincipal) error) (GuestPrincipal, func(), error) {
	var authorized GuestPrincipal
	if ttl <= 0 || ttl > 5*time.Minute || accept == nil {
		return authorized, nil, registry.ErrInvalid
	}
	id, err := registry.NewID("gcall_")
	if err != nil {
		return authorized, nil, err
	}
	err = s.UseGuestGrant(ctx, peer, secret, action, target, func(tx *sql.Tx, guest GuestPrincipal) error {
		if err := reserveGuestCall(ctx, tx, guest, id, ttl, requestsPerMinute); err != nil {
			return err
		}
		authorized = guest
		return accept(tx, guest)
	})
	if err != nil {
		return GuestPrincipal{}, nil, err
	}
	return authorized, s.releaseGuestCall(id), nil
}

// ReserveGuestMutationCallTx charges a stream reservation in the same
// transaction as the caller's idempotency record.
func (s *Service) ReserveGuestMutationCallTx(ctx context.Context, tx *sql.Tx, peer AttestedGuestContext, secret string,
	admitted GuestPrincipal, ttl time.Duration) (func(), error) {
	if ttl <= 0 || ttl > 5*time.Minute {
		return nil, registry.ErrInvalid
	}
	caller, err := verifyGuestGrant(ctx, tx, peer, secret, admitted.Action, admitted.Target)
	if err != nil {
		return nil, err
	}
	if caller != admitted {
		return nil, ErrForbidden
	}
	id, err := registry.NewID("gcall_")
	if err != nil {
		return nil, err
	}
	if err := consumeGuestUse(ctx, tx, caller); err != nil {
		if errors.Is(err, ErrGuestQuota) {
			return nil, errors.Join(ErrForbidden, err)
		}
		return nil, err
	}
	if err := reserveGuestCall(ctx, tx, caller, id, ttl, 0); err != nil {
		return nil, err
	}
	return s.releaseGuestCall(id), nil
}

func reserveGuestCall(ctx context.Context, tx *sql.Tx, guest GuestPrincipal, id string, ttl time.Duration, requestsPerMinute int) error {
	if err := guestConcurrency(ctx, tx, guest); err != nil {
		return err
	}
	if requestsPerMinute > 0 {
		window := time.Now().Unix() / 60
		outcome, err := tx.ExecContext(ctx, `INSERT INTO guest_proxy_rate VALUES(?,?,1)
			ON CONFLICT(grant_id) DO UPDATE SET window=excluded.window,
			uses=CASE WHEN window=excluded.window THEN uses+1 ELSE 1 END
			WHERE window!=excluded.window OR uses<?`, guest.GrantID, window, requestsPerMinute)
		if err != nil {
			return err
		}
		if n, err := outcome.RowsAffected(); err != nil || n != 1 {
			return errors.Join(ErrGuestQuota, err)
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO guest_call_leases VALUES(?,?,?)`, id, guest.GrantID, time.Now().Add(ttl).UnixMilli())
	return err
}

func (s *Service) releaseGuestCall(id string) func() {
	return func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = s.store.DB().ExecContext(cleanup, `DELETE FROM guest_call_leases WHERE id=?`, id)
	}
}

func (s *Service) AuthorizeGuestOperation(ctx context.Context, tx *sql.Tx, peer AttestedGuestContext, secret string,
	admitted GuestPrincipal, op registry.Operation, replay bool, memoryMiB int64) error {
	p, err := verifyGuestGrant(ctx, tx, peer, secret, admitted.Action, admitted.Target)
	if err != nil {
		return err
	}
	if p != admitted || op.PrincipalID != p.ID {
		return ErrForbidden
	}
	if replay {
		var grant string
		if err := tx.QueryRowContext(ctx, `SELECT grant_id FROM guest_operation_authority WHERE operation_id=?`, op.ID).Scan(&grant); err != nil || grant != p.GrantID {
			return ErrForbidden
		}
		return nil
	}
	var children []string
	switch {
	case op.Kind == "create" && p.Action == GuestCreate:
		if p.ManagedAccess {
			allowed, err := registry.ManagedGuestCreateAllowedTx(ctx, tx, peer.MachineID, p.GrantID)
			if err != nil {
				return err
			}
			if !allowed {
				return ErrForbidden
			}
		}
		children = []string{op.MachineID}
	case op.Kind == "fork" && p.Action == GuestFork && p.Target == op.SourceMachineID && p.Automatic:
		children = []string{op.MachineID}
	case rt.IsNativeFork(op.Kind) && p.Action == GuestFork && p.Target == op.MachineID && (p.Automatic || len(op.Children) == 1):
		for _, child := range op.Children {
			children = append(children, child.MachineID)
		}
	case (op.Kind == "delete" || op.Kind == "stop") && p.Action == GuestDelete && p.Target == op.MachineID:
	case (op.Kind == "task_start" || op.Kind == "task_cancel") && (p.Action == GuestTask || p.Action == GuestAgentSession || p.Action == GuestAutomation && op.Kind == "task_start") && p.Target == op.MachineID:
	default:
		return ErrForbidden
	}
	if err := guestConcurrency(ctx, tx, p); err != nil {
		return err
	}
	if err := consumeGuestUse(ctx, tx, p); err != nil {
		return err
	}
	if p.Action == GuestCreate || p.Action == GuestFork {
		limits, err := p.Limits()
		if err != nil {
			return err
		}
		var count, reserved int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(c.reserved_memory_mib),0)
			FROM guest_created_machines c JOIN machines m ON m.id=c.machine_id WHERE c.owner_principal_id=?
			AND c.creator_principal_id=? AND m.deleted_at IS NULL`, p.OwnerID, p.ID).Scan(&count, &reserved); err != nil {
			return err
		}
		size := int64(len(children))
		if size == 0 || memoryMiB < 1 || size > limits.MaximumChildren-count ||
			reserved > limits.MaximumMemoryMiB || memoryMiB > (limits.MaximumMemoryMiB-reserved)/size {
			return ErrGuestQuota
		}
		var expiry int64
		if limits.ChildIdentityUses > 0 {
			if err := tx.QueryRowContext(ctx, "SELECT expires_at FROM guest_grants WHERE id=?", p.GrantID).Scan(&expiry); err != nil {
				return err
			}
		}
		for _, machineID := range children {
			if _, err := tx.ExecContext(ctx, `INSERT INTO guest_created_machines VALUES(?,?,?,?)`, machineID, p.OwnerID, p.ID, memoryMiB); err != nil {
				return err
			}
			if limits.ChildIdentityUses > 0 {
				child, err := s.store.GetMachineSpecTx(ctx, tx, machineID)
				if err != nil {
					return err
				}
				if child.Current.Isolated != nil && *child.Current.Isolated {
					continue
				}
				owner := Principal{ID: p.OwnerID, Scope: Scope{Access: AccessManage}}
				if _, err := s.CreateGuestGrantTx(ctx, tx, owner, GuestGrantSpec{SourceMachineID: machineID,
					Action: GuestRead, Scope: GuestScopeSelf, Automatic: true, MaximumUses: limits.ChildIdentityUses,
					MaximumConcurrent: p.MaximumConcurrent, ExpiresAt: time.UnixMilli(expiry)}); err != nil {
					return err
				}
			}

		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO guest_operation_authority VALUES(?,?,?,?)`, op.ID, p.CredentialID, p.GrantID, p.Revision); err != nil {
		return err
	}
	return registry.AppendEvent(ctx, tx, "auth", op.MachineID, op.ID, map[string]string{"action": p.Action, "grant_id": p.GrantID}, true)
}
