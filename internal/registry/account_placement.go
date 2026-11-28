package registry

import (
	"context"
	"database/sql"
	"time"

	"sandbox-platform/internal/placement"
	rt "sandbox-platform/internal/runtime"
)

// CreatePlacementStatus reports the Worker and runtime checks that apply
// before admission evaluates a particular template, network and resource size.
type CreatePlacementStatus struct {
	WorkerID      string                `json:"worker_id"`
	DesiredMode   string                `json:"desired_mode"`
	ObservedState string                `json:"observed_status"`
	SystemRoutes  []string              `json:"ready_system_runtime_ids"`
	Reason        string                `json:"reason,omitempty"`
	RouteReasons  []placement.Rejection `json:"runtime_rejections,omitempty"`
}

func (s *Store) ListCreatePlacementStatus(ctx context.Context, remoteRoutes []string) ([]CreatePlacementStatus, error) {
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	control, err := readControl(ctx, tx)
	if err != nil {
		return nil, err
	}
	workers, err := placementWorkers(ctx, tx)
	if err != nil {
		return nil, err
	}
	if remoteRoutes == nil {
		remoteRoutes = []string{}
	}
	req := placement.Request{Mode: placement.Auto, Architecture: "x86_64", Hypervisor: "kvm",
		Capabilities: []string{rt.SystemBootCapability}, EligibleRuntimeIDs: remoteRoutes}
	now := time.Now()
	out := make([]CreatePlacementStatus, 0, len(workers))
	for _, worker := range workers {
		v := CreatePlacementStatus{WorkerID: worker.id, DesiredMode: worker.mode, ObservedState: worker.workerStatus, SystemRoutes: []string{}}
		out = append(out, v)
		current := &out[len(out)-1]
		if control.Maintenance {
			current.Reason = "control_maintenance"
			continue
		}
		if worker.id == LocalWorkerID {
			current.Reason = "explicit_runtime"
			continue
		}
		sample, reason, err := workerPlacementRejection(ctx, tx, worker, control.ControlEpoch, "create", req, now)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			current.Reason = reason
			continue
		}
		for _, candidate := range worker.routes {
			if _, reason := candidateRejection(req, candidate, sample); reason != "" {
				current.RouteReasons = append(current.RouteReasons, placement.Rejection{WorkerID: worker.id, RuntimeInstanceID: candidate.route.InstanceID, Reason: reason})
				continue
			}
			current.SystemRoutes = append(current.SystemRoutes, candidate.route.InstanceID)
		}
		if len(current.SystemRoutes) == 0 {
			current.Reason = "no_ready_system_runtime"
		}
	}
	return out, nil
}
