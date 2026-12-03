package platformapi

import (
	"context"
	"errors"
	"time"

	"sandbox-platform/internal/diagnostics"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

// Direct local observations carry no NodeGateway reconciliation or reservation
// watermarks. They live only in the Worker response.
type localWorkerSample struct {
	WorkerID string            `json:"worker_id"`
	Source   string            `json:"source"`
	Budget   localWorkerBudget `json:"budget"`
}

type localWorkerBudget struct {
	placement.Budget
	AllocationSource string `json:"allocation_source,omitempty"`
	PhysicalSource   string `json:"physical_source,omitempty"`
}

func (s *Server) observeLocalWorker(ctx context.Context, v *workerView) {
	ctx, cancel := context.WithTimeout(ctx, placement.MaxQueryDuration)
	defer cancel()
	at := time.Now().UTC()
	workers := map[string]workerclient.Client{}
	ready := 0
	for _, route := range s.Config.Runtime.Custom {
		binding := registry.Binding{WorkerID: rt.LocalWorkerID, RuntimeInstanceID: route.InstanceID, RuntimeBundleID: route.Bundle}
		if adapter, err := s.ForBinding(binding); err == nil && adapter != nil && adapter.Ready(ctx) == nil {
			ready++
		}
		if route.WorkerSocket != "" {
			workers[route.WorkerSocket] = workerclient.Client{Socket: route.WorkerSocket, Bundle: route.Bundle}
		}
	}
	expected := len(s.Config.Runtime.Custom)
	if expected == 0 {
		official := s.OfficialRuntime()
		if official == nil {
			return
		}
		expected = 1
		if official.Ready(ctx) == nil {
			ready++
		}
	}
	if ready == 0 && len(workers) == 0 {
		v.ObservedStatus = "unreachable"
		return
	}
	v.ObservedStatus = "ready"
	if ready < expected {
		v.ObservedStatus = "degraded"
	}

	sample := localWorkerSample{WorkerID: rt.LocalWorkerID, Source: "local_host"}
	for _, worker := range workers {
		health, err := worker.Health(ctx)
		if err != nil {
			v.ObservedStatus = "degraded"
			if health.State == "recovering" {
				v.ObservedStatus = "recovering"
			} else if ready == 0 && health.State == "" {
				v.ObservedStatus = "unreachable"
			}
			return
		}
		if len(workers) > 1 {
			// Separate ledgers can account for the same host. Report its
			// physical sample after checking each broker's readiness.
			continue
		}
		budget, err := worker.Budget(ctx)
		if end, err := worker.Health(ctx); err != nil || end != health {
			v.ObservedStatus = "degraded"
			return
		}
		if err == nil {
			sample.Source = placement.SourceWorkerBudget
			sample.Budget = localWorkerBudget{Budget: budget}
		} else {
			var fault *workerclient.Fault
			if !errors.As(err, &fault) || (fault.Code != "E_UNKNOWN_METHOD" && fault.Code != "E_CAPABILITY_UNSUPPORTED") {
				v.ObservedStatus = "degraded"
				return
			}
		}
	}
	if sample.Budget.Physical == nil {
		host, err := diagnostics.HostBudget(s.Config.StateDir, s.Config.Storage.MinBytes, s.Config.Storage.MinPercent)
		switch {
		case sample.Source == "local_host":
			if err != nil {
				return
			}
			host.Allocated, err = s.DB.MachineResourceRequests(ctx, rt.LocalWorkerID)
			if err != nil {
				return
			}
			sample.Budget = localWorkerBudget{Budget: host, PhysicalSource: "local_host", AllocationSource: "machine_requests"}
		case err == nil:
			// An older broker can provide admission totals without physical counters.
			b := &sample.Budget
			b.Physical, b.Pressure, b.PhysicalSource = host.Physical, host.Pressure, "local_host"
			b.StorageAvailableBytes, b.StorageMinFreeBytes = host.StorageAvailableBytes, host.StorageMinFreeBytes
		}
	}
	if ctx.Err() != nil {
		return
	}
	sample.Budget.Capacity.HeavySlots = int64(s.Config.Lifecycle.Heavy)
	v.Sample, v.SampledAt, v.Fresh = &sample, &at, true
}

// Multiple runtime routes can share a single host broker. A setting for the local
// worker cannot uniquely select between two independent worker catalogs.
func (s *Server) memoryWorker() (workerclient.Client, bool) {
	var local workerclient.Client
	for _, route := range s.Config.Runtime.Custom {
		if route.WorkerSocket == "" {
			continue
		}
		if local.Socket != "" && local.Socket != route.WorkerSocket {
			return workerclient.Client{}, false
		}
		local = workerclient.Client{Socket: route.WorkerSocket, Bundle: route.Bundle}
	}
	return local, true
}
