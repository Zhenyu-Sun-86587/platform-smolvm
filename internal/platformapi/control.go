package platformapi

import (
	"context"
	"sync"
	"time"

	rt "sandbox-platform/internal/runtime"
)

type controlRuntime struct {
	Ready        bool
	Health       rt.Health
	Capabilities map[string]rt.Capability
}

type controlRuntimeCache struct {
	mu      sync.Mutex
	expires time.Time
	status  controlRuntime
}

// Clients read control before each write. Share a brief health observation
// across concurrent reads while fetching the epoch and maintenance flag live.
func (s *Server) runtimeStatus(ctx context.Context) (controlRuntime, error) {
	cache := &s.controlRuntimeCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if time.Now().Before(cache.expires) {
		return cache.status, nil
	}
	status, err := s.observeRuntimeStatus(ctx)
	if err == nil && ctx.Err() == nil {
		cache.status = status
		cache.expires = time.Now().Add(2 * time.Second)
	}
	return status, err
}

// Report host capability observations. Admission still checks the target
// machine, bundle and requested operation independently.
func (s *Server) observeRuntimeStatus(ctx context.Context) (controlRuntime, error) {
	status := controlRuntime{Capabilities: rt.FullStateCapabilities(true)}
	if official := s.OfficialRuntime(); official != nil {
		health, err := official.Health(ctx)
		status.Health = health
		status.Ready = err == nil && official.Ready(ctx) == nil
	}
	routes, err := s.DB.ControlRuntimeRoutes(ctx)
	if err != nil {
		return status, err
	}
	systemReady := false
	for _, route := range routes {
		adapter, err := s.ForBinding(route.Binding)
		if err != nil || adapter == nil {
			continue
		}
		var health rt.Health
		var caps map[string]rt.Capability
		if sample := route.Sample; sample != nil {
			// NodeGateway has already verified the runtime identity and readyz.
			health = rt.Health{Status: "ok", Version: sample.RuntimeVersion}
			caps = make(map[string]rt.Capability, len(sample.Capabilities))
			for _, name := range sample.Capabilities {
				caps[name] = rt.Capability{Status: "supported", Supported: true}
			}
			// Older Workers did not include their version in the heartbeat.
			if health.Version == "" && (!status.Ready || status.Health.Version == "") {
				observed, err := adapter.Health(ctx)
				if err == nil {
					health = observed
				}
			}
		} else if reporter, ok := adapter.(interface {
			RuntimeStatus(context.Context) (rt.Health, map[string]rt.Capability, error)
		}); ok {
			health, caps, err = reporter.RuntimeStatus(ctx)
			if err != nil {
				continue
			}
		} else {
			if adapter.Ready(ctx) != nil {
				continue
			}
			health, _ = adapter.Health(ctx)
			launch, err := s.SystemLaunchCapabilities(ctx, route.BundleRoute())
			if err == nil {
				caps = map[string]rt.Capability{rt.SystemBootCapability: launch.Boot,
					rt.LiveComputeGrowthCapability: launch.Growth, rt.KernelCowLaunchCapability: launch.KernelCow}
			}
		}
		if !status.Ready || status.Health.Version == "" {
			status.Health = health
		}
		status.Ready = true
		if !systemReady {
			status.Capabilities = rt.FullStateCapabilities(false)
			systemReady = true
		}
		for name, cap := range caps {
			cap = rt.TemplateCapability(cap)
			previous, exists := status.Capabilities[name]
			if !exists || cap.Supported || previous.Status == "unknown" {
				status.Capabilities[name] = cap
			}
		}
	}
	return status, nil
}
