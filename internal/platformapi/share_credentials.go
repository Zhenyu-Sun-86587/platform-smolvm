package platformapi

import (
	"context"

	"sandbox-platform/internal/agentauth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

// WithPersonalCredentialsCleared holds the same owner lock as Agent delivery
// until publish commits the machine visibility change.
func (s *Server) WithPersonalCredentialsCleared(ctx context.Context, machineID string, publish func() error) error {
	var owner string
	err := s.DB.ReadDB().QueryRowContext(ctx,
		"SELECT owner_principal_id FROM machine_ownership WHERE machine_id=?", machineID).Scan(&owner)
	if err != nil {
		return err
	}
	unlock, err := s.lockLeaseDelivery(ctx, "agent-auth:"+owner)
	if err != nil {
		return err
	}
	defer unlock()

	machine, err := s.DB.GetMachine(ctx, machineID)
	if err != nil {
		return err
	}
	binding := machine.CurrentBinding
	if binding == nil || binding.PowerState != registry.PowerRunning || binding.RuntimeInstanceObjectID == "" {
		return &lifecycle.Failure{Code: "MACHINE_SHARE_REQUIRES_RUNNING", Message: "Start the machine to clear personal logins before sharing it."}
	}
	for _, provider := range agentauth.Providers {
		payload := agentauth.GuestDelivery{Provider: provider, Clean: true, ClearPersonal: true}
		if err := s.deliverAgentToBinding(ctx, *binding, payload); err != nil {
			return err
		}
	}
	current, err := s.DB.GetMachine(ctx, machineID)
	if err != nil {
		return err
	}
	if current.CurrentBinding == nil || current.CurrentBinding.ExecutionRef() != binding.ExecutionRef() ||
		current.CurrentBinding.PowerState != registry.PowerRunning {
		return registry.ErrGeneration
	}
	if _, err := s.DB.DB().ExecContext(ctx, "DELETE FROM agent_account_deliveries WHERE machine_id=?", machineID); err != nil {
		return err
	}
	return publish()
}
