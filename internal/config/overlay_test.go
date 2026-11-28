package config

import (
	"strings"
	"testing"

	"sandbox-platform/internal/nodeproto"

	"gopkg.in/yaml.v3"
)

func TestManagedRouteDomainRequiresDisjointConfiguredMembers(t *testing.T) {
	const configuration = `
managed_route_domains:
  - route_domain_id: room
    network_id: private-room
    cidr: 10.38.0.0/24
    members:
      - worker_id: worker-a
        runtime_instance_id: runtime-a
        allocation_cidr: 10.38.0.0/25
      - worker_id: worker-b
        runtime_instance_id: runtime-b
        allocation_cidr: 10.38.0.128/25
`
	nodes := []Node{
		{ID: "worker-a", Routes: []NodeRoute{{Route: nodeproto.Route{RuntimeInstanceID: "runtime-a"}}}},
		{ID: "worker-b", Routes: []NodeRoute{{Route: nodeproto.Route{RuntimeInstanceID: "runtime-b"}}}},
	}
	load := func(doc string) []ManagedRouteDomain {
		t.Helper()
		var c Config
		decoder := yaml.NewDecoder(strings.NewReader(doc))
		decoder.KnownFields(true)
		if err := decoder.Decode(&c); err != nil {
			t.Fatal(err)
		}
		return c.ManagedRouteDomains
	}
	if err := validateManagedRouteDomains(load(configuration), nodes); err != nil {
		t.Fatal(err)
	}
	for _, update := range []struct{ old, replacement string }{
		{"10.38.0.128/25", "10.38.0.64/26"},
		{"10.38.0.128/25", "10.38.1.128/25"},
		{"10.38.0.128/25", "10.38.0.128/31"},
		{"runtime-b", "runtime-a"},
	} {
		if err := validateManagedRouteDomains(load(strings.Replace(configuration, update.old, update.replacement, 1)), nodes); err == nil {
			t.Fatalf("accepted invalid member configuration %s", update.replacement)
		}
	}
}
