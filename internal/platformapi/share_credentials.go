package platformapi

import (
	"context"
	"database/sql"
	"errors"

	"sandbox-platform/internal/agentauth"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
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
		if _, err := tx.ExecContext(ctx, "DELETE FROM agent_account_deliveries WHERE machine_id=?", machineID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM agent_machine_bindings WHERE machine_id=?", machineID); err != nil {
			return err
		}
		return s.Auth.EnsureSharedCredentialsTx(ctx, tx, machineID)
	})
}

// prepareForkCredentials runs while the child is still reserved. A shared
// source may have acquired an independent login after its original handoff.
func (s *Server) prepareForkCredentials(ctx context.Context, sourceID string, child registry.Binding, ref rt.ExecutionRef) error {
	ownership, err := s.DB.MachineOwnership(ctx, child.MachineID)
	if errors.Is(err, registry.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	source, err := s.DB.MachineOwnership(ctx, sourceID)
	if err != nil {
		return err
	}
	unlock, err := s.lockLeaseDelivery(ctx, "agent-auth:"+ownership.OwnerPrincipalID)
	if err != nil {
		return err
	}
	defer unlock()
	adapter, err := s.ForBinding(child)
	if err != nil {
		return err
	}
	guest, ok := adapter.(rt.NativeGuestControl)
	if !ok {
		return rt.ErrUnsupported
	}
	samePrivateOwner := ownership.Visibility == registry.MachinePrivate && ownership == source
	var member bool
	if ownership.Visibility == registry.MachinePrivate {
		_, err = s.DB.CurrentOrganization(ctx, ownership.OwnerPrincipalID, "", ownership.OrganizationID)
		if err != nil && !errors.Is(err, registry.ErrNotFound) {
			return err
		}
		member = err == nil
	}
	vault := s.agentVault.ForOrganization(ownership.OrganizationID)
	if samePrivateOwner && member {
		_, _ = s.DB.DB().ExecContext(ctx, `INSERT OR IGNORE INTO agent_machine_bindings(organization_id,principal_id,provider,machine_id,account_id,mode,updated_at)
			SELECT organization_id,principal_id,provider,?,account_id,mode,updated_at
			FROM agent_machine_bindings
			WHERE organization_id=? AND principal_id=? AND machine_id=?`,
			child.MachineID, ownership.OrganizationID, ownership.OwnerPrincipalID, sourceID)
	}
	for _, provider := range agentauth.Providers {
		if !samePrivateOwner || !member {
			payload := agentauth.GuestDelivery{Provider: provider, Clean: true, ClearPersonal: true}
			if err := payload.Apply(ctx, guest, ref); err != nil {
				return err
			}
		}
		if !member {
			continue
		}
		resolved, err := vault.ResolveMachineAccount(ctx, s.DB.ReadDB(), ownership.OwnerPrincipalID, provider, child.MachineID, false)
		if err != nil {
			return err
		}
		if resolved.AssignmentMode == "disabled" {
			payload := agentauth.GuestDelivery{Provider: provider, Clean: true}
			if err := payload.Apply(ctx, guest, ref); err != nil {
				return err
			}
			continue
		}
		if !resolved.HasAccount || !resolved.ShouldSync {
			continue
		}
		credential, method, _, connected, err := vault.LoadAccount(ctx, ownership.OwnerPrincipalID, provider, resolved.AccountID)
		if err != nil {
			return err
		}
		if !connected {
			continue
		}
		payload := agentauth.GuestDelivery{
			Provider: provider, Credential: credential.File(provider), Setup: method == "setup_token",
			Email: credential.Email, AccountID: credential.AccountID,
		}
		if err := payload.Apply(ctx, guest, ref); err != nil {
			return err
		}
	}
	return nil
}
