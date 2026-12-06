package platformapi

import (
	"context"
	"maps"
	"sync"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type controlRuntime struct {
	Ready         bool
	OfficialReady bool
	Profiles      map[rt.BundleRoute]map[string]rt.Capability
	Health        rt.Health
	Capabilities  map[string]rt.Capability
}

type controlRuntimeCache struct {
	mu       sync.Mutex
	expires  time.Time
	status   controlRuntime
	inFlight chan struct{}
}

// Clients read control before each write. Share a brief health observation
// across concurrent reads while fetching the epoch and maintenance flag live.
func (s *Server) runtimeStatus(ctx context.Context) (controlRuntime, error) {
	cache := &s.controlRuntimeCache
	for {
		cache.mu.Lock()
		if time.Now().Before(cache.expires) {
			status := cache.status
			cache.mu.Unlock()
			return status, nil
		}
		if waitCh := cache.inFlight; waitCh != nil {
			cache.mu.Unlock()
			select {
			case <-ctx.Done():
				return controlRuntime{}, ctx.Err()
			case <-waitCh:
				continue
			}
		}
		waitCh := make(chan struct{})
		cache.inFlight = waitCh
		cache.mu.Unlock()

		status, err := s.observeRuntimeStatus(ctx)

		cache.mu.Lock()
		if err == nil && ctx.Err() == nil {
			cache.status = status
			cache.expires = time.Now().Add(2 * time.Second)
		}
		cache.inFlight = nil
		close(waitCh)
		cache.mu.Unlock()
		return status, err
	}
}

// Report host capability observations. Admission still checks the target
// machine, bundle and requested operation independently.
func (s *Server) observeRuntimeStatus(ctx context.Context) (controlRuntime, error) {
	status := controlRuntime{Capabilities: rt.FullStateCapabilities(true), Profiles: make(map[rt.BundleRoute]map[string]rt.Capability)}
	if official := s.OfficialRuntime(); official != nil {
		health, err := official.Health(ctx)
		status.Health = health
		status.OfficialReady = err == nil && official.Ready(ctx) == nil
		status.Ready = status.OfficialReady
	}
	routes, err := s.DB.ControlRuntimeRoutes(ctx)
	if err != nil {
		return status, err
	}
	var bindings []registry.Binding
	if len(routes) > 0 {
		status.Capabilities = rt.FullStateCapabilities(false)
		bindings, err = s.DB.ObservedSystemBindings(ctx, time.Now().Add(-time.Duration(s.Config.Lifecycle.StatusStale)*time.Second))
		if err != nil {
			return status, err
		}
	}
	type routeProbe struct {
		ok     bool
		route  rt.BundleRoute
		health rt.Health
		caps   map[string]rt.Capability
	}
	probes := make([]routeProbe, len(routes))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, route := range routes {
		if ctx.Err() != nil {
			break
		}
		adapter, err := s.ForBinding(route.Binding)
		if err != nil || adapter == nil {
			continue
		}
		if sample := route.Sample; sample != nil && sample.RuntimeVersion != "" {
			// NodeGateway has already verified the runtime identity and readyz.
			caps := make(map[string]rt.Capability, len(sample.Capabilities))
			for _, name := range sample.Capabilities {
				caps[name] = rt.Capability{Status: "supported", Supported: true}
			}
			probes[i] = routeProbe{
				ok:     true,
				route:  route.BundleRoute(),
				health: rt.Health{Status: "ok", Version: sample.RuntimeVersion},
				caps:   caps,
			}
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return status, ctx.Err()
		}
		wg.Add(1)
		sample := route.Sample
		go func(idx int, rtRoute rt.BundleRoute, ad rt.Adapter) {
			defer wg.Done()
			defer func() { <-sem }()
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if sample != nil {
				caps := make(map[string]rt.Capability, len(sample.Capabilities))
				for _, name := range sample.Capabilities {
					caps[name] = rt.Capability{Status: "supported", Supported: true}
				}
				health := rt.Health{Status: "ok"}
				if h, err := ad.Health(probeCtx); err == nil && h.Version != "" {
					health = h
				}
				probes[idx] = routeProbe{ok: true, route: rtRoute, health: health, caps: caps}
				return
			}
			if reporter, ok := ad.(interface {
				RuntimeStatus(context.Context) (rt.Health, map[string]rt.Capability, error)
			}); ok {
				health, caps, err := reporter.RuntimeStatus(probeCtx)
				if err != nil {
					return
				}
				probes[idx] = routeProbe{ok: true, route: rtRoute, health: health, caps: caps}
				return
			}
			if ad.Ready(probeCtx) != nil {
				return
			}
			health, _ := ad.Health(probeCtx)
			var caps map[string]rt.Capability
			if launch, err := s.SystemLaunchCapabilities(probeCtx, rtRoute); err == nil {
				caps = map[string]rt.Capability{rt.SystemBootCapability: launch.Boot,
					rt.LiveComputeGrowthCapability: launch.Growth, rt.KernelCowLaunchCapability: launch.KernelCow}
			}
			probes[idx] = routeProbe{ok: true, route: rtRoute, health: health, caps: caps}
		}(i, route.BundleRoute(), adapter)
	}
	wg.Wait()
	for _, probe := range probes {
		if !probe.ok {
			continue
		}
		if !status.Ready || status.Health.Version == "" {
			status.Health = probe.health
		}
		status.Ready = true
		profile := rt.FullStateCapabilities(false)
		maps.Copy(profile, probe.caps)
		status.Profiles[probe.route] = profile
	}
	for _, b := range bindings {
		profile := status.Profiles[b.BundleRoute()]
		if profile == nil {
			continue
		}
		for _, kind := range []string{rt.Standby, rt.Wake, "stop"} {
			key := rt.NativePowerCapability(kind)
			if cap := s.NativePowerCapability(b, kind); cap.Supported && !profile[key].Supported && profile[key].Status != "unsupported" {
				profile[key] = cap
			}
		}
	}
	// A feature is available if any observed route supports it. A negative
	// result is conclusive only when every observed route rules it out.
	if len(status.Profiles) > 0 {
		status.Capabilities = make(map[string]rt.Capability)
	}
	for _, route := range routes {
		caps := status.Profiles[route.BundleRoute()]
		for name, cap := range caps {
			cap = rt.TemplateCapability(cap)
			previous, exists := status.Capabilities[name]
			if !exists || (!previous.Supported && cap.Supported) || (previous.Status == "unsupported" && cap.Status == "unknown") {
				status.Capabilities[name] = cap
			}
		}
	}
	return status, nil
}
