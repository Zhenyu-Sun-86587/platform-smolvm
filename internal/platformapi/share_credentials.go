package platformapi

import (
	"context"
	"database/sql"

	"sandbox-platform/internal/agentauth"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

// WithPersonalCredentialsCleared holds the same owner lock as Agent delivery
// until publish commits the machine visibility change.
func (s *Server) WithPersonalCredentialsCleared(ctx context.Context, actor auth.Principal, machineID string, publish func(func(context.Context, *sql.Tx) error) error) error {
	ownership, err := s.DB.MachineOwnership(ctx, machineID)
	if err != nil {
		return err
	}
	unlock, err := s.lockLeaseDelivery(ctx, "agent-auth:"+ownership.OwnerPrincipalID)
	if err != nil {
		return err
	}
	defer unlock()

	binding, release, err := s.Access(ctx, actor, machineID)
	if err != nil {
		return err
	}
	defer release()
	var run int64
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT agent_auth_run FROM runtime_bindings WHERE id=?", binding.ID).Scan(&run); err != nil {
		return err
	}
	for _, provider := range agentauth.Providers {
		payload := agentauth.GuestDelivery{Provider: provider, Clean: true, ClearPersonal: true}
		if err := s.deliverAgentToBinding(ctx, binding, payload); err != nil {
			return err
		}
	}
	return publish(func(ctx context.Context, tx *sql.Tx) error {
		current, err := registry.MachineOwnershipTx(ctx, tx, machineID)
		if err != nil {
			return err
		}
		if current != ownership {
			return registry.ErrRevision
		}
		var sameExecution bool
		ref := binding.ExecutionRef()
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM machines m JOIN runtime_bindings b ON b.id=m.current_binding_id
			WHERE m.id=? AND m.deleted_at IS NULL AND b.id=? AND b.runtime_instance_object_id=?
			  AND b.incarnation_id=? AND b.execution_epoch=? AND b.agent_auth_run=? AND b.power_state='running'
		)`, machineID, binding.ID, ref.InstanceID, ref.IncarnationID, ref.ExecutionEpoch, run).Scan(&sameExecution)
		if err != nil {
			return err
		}
		if !sameExecution {
			return registry.ErrGeneration
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM agent_account_deliveries WHERE machine_id=?", machineID)
		return err
	})
}
