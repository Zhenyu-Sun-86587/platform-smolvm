package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/templates"
)

// WarmPoolNetwork reads the same network defaults as System Create. Remote
// topology comes from the owning node's reported runtime profile.
func (e *Engine) WarmPoolNetwork(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, route rt.BundleRoute, templateID string) (*rt.LaunchNetwork, error) {
	var id, mode, desktop string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(json_extract(settings_json,'$.default_network_id'),''),
		COALESCE(json_extract(settings_json,'$.default_network_mode'),''),
		COALESCE(json_extract(spec_json,'$.desktop_profile'),'')
		FROM meta JOIN templates t ON t.id=? WHERE meta.id=1`, templateID).Scan(&id, &mode, &desktop)
	if err != nil {
		return nil, err
	}
	if route.Owner() == registry.LocalWorkerID {
		return e.LocalSystemNetwork(route.InstanceID, nil, id, mode, templates.HasDesktop(desktop))
	}
	sample, _, err := e.DB.GetWorkerSample(ctx, route.Owner())
	if err != nil {
		return nil, err
	}
	var selection *rt.LaunchNetwork
	if id != "" || mode != "" {
		selection = &rt.LaunchNetwork{NetworkID: id, Mode: mode}
	}
	for _, p := range sample.Profiles {
		if p.RuntimeInstanceID == route.InstanceID && p.LocalInstanceID == route.LocalID() && p.BundleID == route.BundleID {
			if network, ok := p.LaunchNetwork(selection); ok {
				return network, nil
			}
		}
	}
	return nil, rt.ErrUnavailable
}

func eligibleWarmNetwork(n *rt.LaunchNetwork) bool {
	if n == nil {
		return true
	}
	prefix, err := netip.ParsePrefix(n.CIDR)
	return n.Mode == rt.NativeNetwork && n.NetworkID != "" && n.RouteDomainID != "" &&
		err == nil && prefix.Addr().Is4() && prefix.Addr().IsPrivate() && prefix.Masked().String() == n.CIDR
}

// The fork receipt attests the guest identity and root writer. Publication of
// the private IP is a separate Worker receipt scoped to the child execution.
func checkWarmNetwork(ctx context.Context, adapter rt.Adapter, inv rt.NativeInventory, network *rt.LaunchNetwork) error {
	if network == nil {
		return nil
	}
	worker := workerclient.ForAdapter(adapter, inv.Execution.BundleDigest)
	if worker == nil {
		return rt.ErrUnsupported
	}
	ref := workerExecutionRef(inv.Execution.ExecutionRef)
	a, err := worker.LookupAttachment(ctx, ref)
	if err != nil {
		return errors.Join(rt.ErrUnavailable, err)
	}
	lease := a.Lease
	net := lease.Attachment
	prefix, err := netip.ParsePrefix(network.CIDR)
	if err != nil || lease.Execution != ref || lease.RouteID != inv.Execution.RouteID || lease.Bundle != inv.Execution.BundleDigest || lease.HostBootID != inv.Execution.HostBootID ||
		lease.State != "attached" || lease.Gate != "open" || a.NetworkID != network.NetworkID ||
		net.Mode != rt.NativeNetwork || net.RouteDomain != network.RouteDomainID || net.GuestAddress != net.Address || !net.Address.IsPrivate() || !prefix.Contains(net.Address) {
		return registry.ErrStaleObservation
	}
	return nil
}
