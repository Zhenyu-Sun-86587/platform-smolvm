package runtime

import "context"

type EgressAllowlist struct {
	Hosts   []string
	CIDRs   []string
	DenyAll bool
}

// EgressControl is supplied by runtimes that enforce an allowlist on the VM's outbound NIC.
type EgressControl interface {
	SetEgressAllowlist(context.Context, string, EgressAllowlist) (Observation, error)
}
