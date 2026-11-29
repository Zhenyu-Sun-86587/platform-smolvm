package platformapi

import (
	"context"
	"errors"
	"slices"

	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type hostBoundTrustStatus struct {
	Status          string `json:"status"`
	ReasonCode      string `json:"reason_code,omitempty"`
	MachineRevision int64  `json:"machine_revision"`
	ExecutionEpoch  int64  `json:"execution_epoch,omitempty"`
	CASHA256        string `json:"ca_sha256,omitempty"`
}

func (s *Server) hostBoundTrustStatus(ctx context.Context, m registry.Machine) (hostBoundTrustStatus, error) {
	out := hostBoundTrustStatus{Status: "unavailable", MachineRevision: m.Revision}
	available, err := environment.HostBoundSchemaAvailable(ctx, s.DB.ReadDB())
	if err != nil {
		return out, err
	}
	if !available {
		out.ReasonCode = "HOST_BOUND_SECRET_TRANSPORT_REQUIRED"
		return out, nil
	}
	_, plan, err := s.environmentStore().HostBoundPlan(ctx, m.ID)
	if err != nil {
		return out, environmentError(err)
	}
	if m.CurrentBinding != nil {
		out.ExecutionEpoch = m.CurrentBinding.ExecutionEpoch
	}
	if len(plan) == 0 {
		out.Status = "not_configured"
		return out, nil
	}
	if m.CurrentBinding == nil || out.ExecutionEpoch < 1 || servicePower(m.CurrentBinding) != registry.PowerRunning {
		out.Status = "execution_required"
		return out, nil
	}
	binding := *m.CurrentBinding
	if err := s.DB.CheckWorkerEntrance(ctx, binding.WorkerID, "access"); err != nil {
		switch {
		case errors.Is(err, registry.ErrWorkerMaintenance):
			out.ReasonCode = "WORKER_MAINTENANCE"
		case errors.Is(err, registry.ErrWorkerIdentityConflict), errors.Is(err, registry.ErrNotFound):
			out.ReasonCode = "HOST_BOUND_WORKER_UNAVAILABLE"
		default:
			return out, err
		}
		return out, nil
	}
	adapter, err := s.ForBinding(binding)
	if err != nil {
		out.ReasonCode = "HOST_BOUND_WORKER_UNAVAILABLE"
		return out, nil
	}
	if _, supported := adapter.(rt.NativeGuestControl); !supported || workerclient.HostBoundForAdapter(adapter, binding.RuntimeBundleID) == nil {
		out.ReasonCode = "HOST_BOUND_SECRET_TRANSPORT_REQUIRED"
		return out, nil
	}
	out.Status = "trust_required"
	trust, err := s.readHostBoundTrust(ctx, binding)
	if err == nil && slices.Equal(trust.domains, hostBoundDomains(plan)) && trust.digest != "" {
		if trust.workerConfirmed {
			out.CASHA256 = trust.digest
			out.Status = "installed"
		} else {
			out.Status = "unavailable"
			out.ReasonCode = "HOST_BOUND_RECONCILIATION_REQUIRED"
		}
	}
	return out, err
}
