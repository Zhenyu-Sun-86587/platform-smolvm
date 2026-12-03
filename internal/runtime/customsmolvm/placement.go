package customsmolvm

import (
	"context"
	"errors"
	"runtime"
	"slices"

	"sandbox-platform/internal/placement"
	rt "sandbox-platform/internal/runtime"
)

// PlacementProfile reads Serve's process identity separately from resourced's
// OS boot and broker session. Capabilities come from the verified handshake.
func (a *Adapter) PlacementProfile(ctx context.Context) (placement.RuntimeProfile, error) {
	p := placement.RuntimeProfile{LocalInstanceID: a.route.InstanceID, BundleID: a.route.Bundle, Reader: a.route.Reader}
	endpoint, h, err := a.connect(ctx)
	if err != nil {
		return p, err
	}
	defer endpoint.CloseIdleConnections()
	if err = get(ctx, endpoint, "/readyz", nil); err != nil {
		return p, err
	}
	var observed struct {
		Process string `json:"boot_id"`
	}
	if err = get(ctx, endpoint, "/capacity", &observed); err != nil {
		return p, err
	}
	if observed.Process == "" || runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return p, errors.New("unqualified Serve platform or missing Serve process identity")
	}
	p.RuntimeProcessID, p.Architecture, p.Hypervisor = observed.Process, "x86_64", "kvm"
	a.qualifyLocal(ctx, h)
	for name, c := range a.reportedCapabilities(h) {
		if c.Supported {
			p.Capabilities = append(p.Capabilities, name)
		}
	}
	slices.Sort(p.Capabilities)
	for _, network := range a.route.PrivateNetworks {
		p.Networks = append(p.Networks, placement.Network{ID: network.ID, CIDR: network.CIDR, RouteDomainID: network.RouteDomainID})
	}
	p.DefaultNetwork = a.route.DefaultNetworkID
	var health rt.Health
	if err := get(ctx, endpoint, "/health", &health); err == nil {
		p.RuntimeVersion = health.Version
	}
	p.Ready = true
	return p, nil
}
