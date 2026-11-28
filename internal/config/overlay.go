package config

import (
	"fmt"
	"net/netip"

	"sandbox-platform/internal/nodeproto"
)

type ManagedRouteDomain struct {
	ID        string               `yaml:"route_domain_id"`
	NetworkID string               `yaml:"network_id"`
	CIDR      netip.Prefix         `yaml:"cidr"`
	Members   []ManagedRouteMember `yaml:"members"`
}

type ManagedRouteMember struct {
	WorkerID          string       `yaml:"worker_id"`
	RuntimeInstanceID string       `yaml:"runtime_instance_id"`
	AllocationCIDR    netip.Prefix `yaml:"allocation_cidr"`
}

func validateManagedRouteDomains(domains []ManagedRouteDomain, nodes []Node) error {
	routes := make(map[[2]string]bool)
	for _, node := range nodes {
		for _, route := range node.Routes {
			routes[[2]string{node.ID, route.RuntimeInstanceID}] = true
		}
	}
	ids := make(map[string]bool)
	workers := make(map[string]bool)
	for _, domain := range domains {
		if !nodeproto.ValidID(domain.ID) || ids[domain.ID] || !nodeproto.ValidID(domain.NetworkID) ||
			!privateRoutePrefix(domain.CIDR) || domain.CIDR.Bits() > 30 || len(domain.Members) < 2 || len(domain.Members) > min(33, len(nodes)) {
			return fmt.Errorf("managed route domain %q requires a unique ID, a private IPv4 network and two to 33 enrolled Worker routes", domain.ID)
		}
		ids[domain.ID] = true
		var allocations []netip.Prefix
		for _, member := range domain.Members {
			pool := member.AllocationCIDR
			if workers[member.WorkerID] || !routes[[2]string{member.WorkerID, member.RuntimeInstanceID}] ||
				!privateRoutePrefix(pool) || pool.Bits() > 30 || pool.Bits() <= domain.CIDR.Bits() || !domain.CIDR.Contains(pool.Addr()) {
				return fmt.Errorf("managed route domain %q requires distinct enrolled Workers across domains and contained allocation CIDRs no narrower than /30", domain.ID)
			}
			for _, other := range allocations {
				if other.Overlaps(pool) {
					return fmt.Errorf("managed route domain %q has overlapping allocation CIDRs", domain.ID)
				}
			}
			workers[member.WorkerID] = true
			allocations = append(allocations, pool)
		}
	}
	return nil
}

func privateRoutePrefix(prefix netip.Prefix) bool {
	if !prefix.IsValid() || !prefix.Addr().Is4() || prefix != prefix.Masked() {
		return false
	}
	for _, private := range []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	} {
		if prefix.Bits() >= private.Bits() && private.Contains(prefix.Addr()) {
			return true
		}
	}
	return false
}
