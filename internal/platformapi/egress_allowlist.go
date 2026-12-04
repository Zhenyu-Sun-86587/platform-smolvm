package platformapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type egressAllowlistView struct {
	Entries   []string `json:"entries"`
	Revision  int64    `json:"revision"`
	Available bool     `json:"available"`
}

type egressAllowlistChange struct {
	Entries  []string                `json:"entries"`
	Revision int64                   `json:"revision"`
	Expected *workerclient.Execution `json:"expected,omitempty"`
}

func (s *Server) egressAllowlistRoutes() {
	const path = "/v1/machines/{machine}/egress-allowlist"
	s.route("GET "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		id := r.PathValue("machine")
		if err := p.Authorize(auth.ActionRead, id); err != nil {
			return err
		}
		ctx := r.Context()
		machine, adapter, available, err := s.egressTarget(ctx, id)
		if err != nil {
			return err
		}
		view := egressAllowlistView{Revision: machine.Revision, Entries: []string{}, Available: available}
		if available {
			view.Entries, err = readEgressAllowlist(ctx, adapter, *machine.CurrentBinding)
			var fault *workerclient.Fault
			if errors.Is(err, rt.ErrUnsupported) || errors.As(err, &fault) && fault.Code == "E_FENCE_UNPROVEN" {
				view.Entries, view.Available = []string{}, false
			} else if err != nil {
				return err
			}
		}
		return write(w, http.StatusOK, view)
	})
	s.route("PUT "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		id := r.PathValue("machine")
		if err := p.Authorize(auth.ActionManage, id); err != nil {
			return err
		}
		var request struct {
			Entries *[]string `json:"entries"`
		}
		if err := decode(r, &request); err != nil {
			return err
		}
		if request.Entries == nil {
			return registry.ErrInvalid
		}
		entries, _, err := normalizeEgressAllowlist(*request.Entries)
		if err != nil {
			return err
		}
		machine, _, available, err := s.egressTarget(r.Context(), id)
		if err != nil {
			return err
		}
		if !available {
			return egressAllowlistUnavailable()
		}
		expected, err := revision(r)
		if err != nil {
			return err
		}
		change := egressAllowlistChange{Entries: entries, Revision: expected}
		if machine.CurrentBinding.RuntimeBundleID != "" {
			execution := lifecycle.WorkerExecution(*machine.CurrentBinding)
			change.Expected = &execution
		}
		return s.accept(w, r, p, patchMachine{EgressAllowlist: &change},
			registry.AcceptRequest{Kind: "configure", MachineID: id, ExpectedGeneration: machine.BindingGeneration})
	})
}

func (s *Server) egressTarget(ctx context.Context, id string) (registry.Machine, rt.Adapter, bool, error) {
	machine, err := s.DB.GetMachine(ctx, id)
	if err != nil {
		return machine, nil, false, err
	}
	if machine.DeletedAt != nil {
		return machine, nil, false, registry.ErrNotFound
	}
	binding := machine.CurrentBinding
	if binding == nil {
		return machine, nil, false, nil
	}
	adapter, err := s.ForBinding(*binding)
	if binding.RuntimeBundleID != "" {
		worker := workerclient.EgressForAdapter(adapter, binding.RuntimeBundleID)
		available := worker != nil && binding.RuntimeInstanceObjectID != "" &&
			binding.IncarnationID != "" && binding.ExecutionEpoch > 0 && binding.PowerState == registry.PowerRunning
		return machine, adapter, available, err
	}
	_, available := adapter.(rt.EgressControl)
	return machine, adapter, available, err
}

func readEgressAllowlist(ctx context.Context, adapter rt.Adapter, binding registry.Binding) ([]string, error) {
	if binding.RuntimeBundleID != "" {
		worker := workerclient.EgressForAdapter(adapter, binding.RuntimeBundleID)
		if worker == nil {
			return nil, rt.ErrUnsupported
		}
		policy, err := worker.GetEgressAllowlist(ctx, lifecycle.WorkerExecution(binding))
		if err != nil {
			var fault *workerclient.Fault
			if errors.As(err, &fault) && fault.Code == "E_STALE_EXECUTION" {
				return nil, registry.ErrGeneration
			}
			return nil, err
		}
		if policy.DenyAll {
			return []string{"none"}, nil
		}
		observation := rt.Observation{AllowedCIDRs: policy.CIDRs}
		for _, host := range policy.Hosts {
			if !strings.HasPrefix(host, "*.") {
				host = "=" + host
			}
			observation.AllowedHosts = append(observation.AllowedHosts, host)
		}
		if len(policy.CIDRs) == 0 && len(policy.Hosts) == 0 {
			return []string{}, nil
		}
		return observedEgressAllowlist(observation), nil
	}
	observation, err := adapter.Observe(ctx, binding.RuntimeName)
	if err != nil {
		return nil, err
	}
	if observation.Labels["platform.binding"] != binding.ID {
		return nil, registry.ErrGeneration
	}
	return observedEgressAllowlist(observation), nil
}

func egressAllowlistUnavailable() error {
	return &rt.CapabilityError{Capability: "network.egress_allowlist", Status: rt.Capability{
		Status: "unsupported", ReasonCode: "MACHINE_EGRESS_ALLOWLIST_UNSUPPORTED",
		Message: "The machine runtime does not provide a writable outbound filter for this execution.",
	}}
}

func applyEgressAllowlist(ctx context.Context, j *lifecycle.Job, change egressAllowlistChange) error {
	entries, policy, err := normalizeEgressAllowlist(change.Entries)
	if err != nil {
		return err
	}
	if j.Intent.Stage != "egress_allowlist" {
		if err := j.Stage(ctx, "egress_allowlist", ""); err != nil {
			return err
		}
	}
	if j.Binding.RuntimeBundleID != "" {
		worker := workerclient.EgressForAdapter(j.Runtime, j.Binding.RuntimeBundleID)
		if worker == nil || j.Binding.PowerState != registry.PowerRunning {
			return egressAllowlistUnavailable()
		}
		if change.Expected == nil || *change.Expected != lifecycle.WorkerExecution(j.Binding) {
			return &lifecycle.Failure{Code: "E_STALE_EXECUTION", Message: "The admitted machine execution is no longer current."}
		}
		_, err = worker.ApplyEgressAllowlist(ctx, workerclient.ApplyEgressRequest{
			Expected: *change.Expected,
			Policy: workerclient.EgressPolicy{PolicyRevision: change.Revision, Hosts: policy.Hosts, CIDRs: policy.CIDRs,
				DenyAll: policy.DenyAll},
		})
		if errors.Is(err, rt.ErrUnsupported) {
			return egressAllowlistUnavailable()
		}
		if err != nil {
			var fault *workerclient.Fault
			if errors.As(err, &fault) {
				return &lifecycle.Failure{Code: fault.Code, Message: fault.Message}
			}
			return err
		}
	} else {
		control, ok := j.Runtime.(rt.EgressControl)
		if !ok {
			return egressAllowlistUnavailable()
		}
		if _, err := readEgressAllowlist(ctx, j.Runtime, j.Binding); err != nil {
			return err
		}
		observation, err := control.SetEgressAllowlist(ctx, j.Binding.RuntimeName, policy)
		if err != nil {
			return err
		}
		if observation.Labels["platform.binding"] != j.Binding.ID {
			return rt.ErrUncertain
		}
	}
	j.Written = true
	return j.Done(ctx, registry.TransitionRequest{Effect: "applied", Result: lifecycle.JSON(map[string]any{
		"machine_id": j.Op.MachineID, "entries": entries,
	})})
}

func normalizeEgressAllowlist(input []string) ([]string, rt.EgressAllowlist, error) {
	policy := rt.EgressAllowlist{Hosts: []string{}, CIDRs: []string{}}
	entries := make([]string, 0, len(input))
	if len(input) > 256 {
		return nil, policy, fmt.Errorf("%w: the allowlist supports up to 256 entries", registry.ErrInvalid)
	}
	for _, raw := range input {
		entry := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
		switch {
		case entry == "none":
			policy.DenyAll = true
		default:
			if address, err := netip.ParseAddr(entry); err == nil && address.Zone() == "" {
				prefix := netip.PrefixFrom(address, address.BitLen())
				if !publicEgressPrefix(prefix) {
					return nil, policy, fmt.Errorf("%w: egress addresses must be public IPv4 addresses", registry.ErrInvalid)
				}
				entries = append(entries, address.String())
				policy.CIDRs = append(policy.CIDRs, prefix.String())
				continue
			}
			if prefix, err := netip.ParsePrefix(entry); err == nil {
				prefix = prefix.Masked()
				if !publicEgressPrefix(prefix) {
					return nil, policy, fmt.Errorf("%w: egress ranges must contain only public IPv4 addresses", registry.ErrInvalid)
				}
				entries = append(entries, prefix.String())
				policy.CIDRs = append(policy.CIDRs, prefix.String())
				continue
			}
			base, wildcard := strings.CutPrefix(entry, "*.")
			base, err := idna.Lookup.ToASCII(strings.TrimSuffix(base, "."))
			if err != nil || !config.DNSHostname(base) {
				return nil, policy, fmt.Errorf("%w: invalid egress hostname, IP or CIDR", registry.ErrInvalid)
			}
			if wildcard {
				if _, err := publicsuffix.EffectiveTLDPlusOne(base); err != nil || sharedEgressWildcard(base) {
					return nil, policy, fmt.Errorf("%w: a wildcard must be below a registrable domain", registry.ErrInvalid)
				}
				base = "*." + base
			}
			entries = append(entries, base)
			policy.Hosts = append(policy.Hosts, base)
		}
	}
	if len(entries) > 0 {
		policy.DenyAll = false
	} else if policy.DenyAll {
		entries = append(entries, "none")
	}
	policy.Hosts = uniqueEgressEntries(policy.Hosts)
	policy.CIDRs = uniqueEgressEntries(policy.CIDRs)
	return uniqueEgressEntries(entries), policy, nil
}

var nonPublicIPv4Ranges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("224.0.0.0/3"),
}

func publicEgressPrefix(prefix netip.Prefix) bool {
	return prefix.Addr().Is4() && !slices.ContainsFunc(nonPublicIPv4Ranges, prefix.Overlaps)
}

func sharedEgressWildcard(host string) bool {
	switch host {
	case "amazonaws.com", "cloudfront.net", "github.io", "herokuapp.com", "pages.dev", "vercel.app", "workers.dev":
		return true
	default:
		return false
	}
}

func observedEgressAllowlist(observation rt.Observation) []string {
	entries := make([]string, 0, len(observation.AllowedCIDRs)+len(observation.AllowedHosts))
	if len(observation.AllowedHosts) == 0 && slices.Contains(observation.AllowedCIDRs, "0.0.0.0/0") &&
		slices.Contains(observation.AllowedCIDRs, "::/0") {
		return entries
	}
	for _, cidr := range observation.AllowedCIDRs {
		prefix, err := netip.ParsePrefix(cidr)
		if err == nil && prefix.Bits() == prefix.Addr().BitLen() {
			cidr = prefix.Addr().String()
		}
		entries = append(entries, cidr)
	}
	for _, name := range observation.AllowedHosts {
		if exact, ok := strings.CutPrefix(name, "="); ok {
			entries = append(entries, exact)
		} else {
			entries = append(entries, name)
			if !strings.HasPrefix(name, "*.") {
				entries = append(entries, "*."+name)
			}
		}
	}
	if len(entries) == 0 && (observation.AllowedCIDRs != nil || observation.AllowedHosts != nil) {
		return []string{"none"}
	}
	return uniqueEgressEntries(entries)
}

func uniqueEgressEntries(entries []string) []string {
	slices.Sort(entries)
	return slices.Compact(entries)
}
