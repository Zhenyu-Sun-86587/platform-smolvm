package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
	"sandbox-platform/internal/runtime/workerclient"
)

type networkPoolWorker struct {
	*poolWorker
	workerclient.BindingControl
	attachment  workerclient.NetworkAttachment
	lookups     int
	lookupErr   error
	membership  workerclient.NetworkMembershipRequest
	dns         workerclient.PrivateDNSRequest
	receiptName string
}

func (w *networkPoolWorker) LookupAttachment(_ context.Context, ref workerclient.Execution) (workerclient.NetworkAttachment, error) {
	w.lookups++
	inst := w.instances[ref.InstanceID]
	if inst == nil || !strings.HasPrefix(ref.InstanceID, "dfwchild-") || inst.binding.IncarnationID == nil ||
		*inst.binding.IncarnationID != ref.IncarnationID || inst.binding.ExecutionEpoch != ref.Epoch {
		return workerclient.NetworkAttachment{}, registry.ErrStaleObservation
	}
	a := w.attachment
	a.Lease.Execution = ref
	return a, w.lookupErr
}

func (w *networkPoolWorker) ApplyMachineNetworkMembership(_ context.Context, request workerclient.NetworkMembershipRequest) (workerclient.NetworkMembership, error) {
	w.membership = request
	return request.Membership, nil
}

func (w *networkPoolWorker) SetPrivateMachineDNS(_ context.Context, request workerclient.PrivateDNSRequest) (workerclient.PrivateDNSReceipt, error) {
	if request.Expected != w.membership.Expected {
		return workerclient.PrivateDNSReceipt{}, registry.ErrStaleObservation
	}
	w.dns = request
	if w.receiptName != "" {
		return workerclient.PrivateDNSReceipt{Name: w.receiptName}, nil
	}
	return workerclient.PrivateDNSReceipt{Name: request.Name}, nil
}

func TestWarmPoolClaimsChildOnPublishedDefaultNetwork(t *testing.T) {
	synctest.Test(t, testWarmPoolDefaultNetwork)
}

func testWarmPoolDefaultNetwork(t *testing.T) {
	ctx := t.Context()
	e, pool, profile := newPoolTestEngine(t)
	route, err := e.DB.GetRuntimeRoute(ctx, profile.RuntimeInstanceID)
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := e.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := e.DB.GetTemplate(ctx, profile.TemplateID)
	if err != nil {
		t.Fatal(err)
	}
	var owner string
	if err := e.DB.ReadDB().QueryRowContext(ctx, "SELECT principal_id FROM installation_owner").Scan(&owner); err != nil {
		t.Fatal(err)
	}
	worker := &networkPoolWorker{poolWorker: pool}
	e.runtimes = rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: worker})
	e.Config.WarmPool = []config.WarmPoolProfile{profile}
	tick := func(n int) {
		t.Helper()
		for range n {
			if err := e.maintainWarmPool(ctx); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
		}
	}
	slot := func(name string) warmSlot {
		t.Helper()
		slots, err := e.warmSlots(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return slots[name]
	}
	legacy := WarmPoolPrefix(ctl.InstallationID, profile, route, tpl.ImageDigest)
	tick(5)
	old := slot(legacy)
	if old.ready == "" {
		t.Fatal("networkless pool failed to become ready")
	}
	network := rt.LaunchNetwork{NetworkID: "selfhost-default", Mode: rt.NativeNetwork, CIDR: "10.203.0.0/24", RouteDomainID: "selfhost-egress"}
	e.Config.Runtime.Custom = []customsmolvm.Route{{InstanceID: route.InstanceID, DefaultNetworkID: network.NetworkID,
		PrivateNetworks: []customsmolvm.PrivateNetwork{{ID: network.NetworkID, RouteDomainID: network.RouteDomainID, CIDR: network.CIDR}}}}
	name := WarmPoolPrefixForNetwork(ctl.InstallationID, profile, route, tpl.ImageDigest, &network)
	worker.attachment.NetworkID = network.NetworkID
	lease := &worker.attachment.Lease
	lease.State, lease.Gate = "attached", "closed"
	lease.HostBootID, lease.RouteID, lease.Bundle = "boot", "deep", route.BundleID
	lease.Attachment.Mode, lease.Attachment.RouteDomain = network.Mode, network.RouteDomainID
	lease.Attachment.Address = netip.MustParseAddr("10.203.0.8")
	lease.Attachment.GuestAddress = lease.Attachment.Address
	tick(12)
	golden := worker.instances[name]
	if name == legacy || golden == nil || golden.launch.Parameters.Network == nil || *golden.launch.Parameters.Network != network ||
		slot(legacy).claim != warmSlotRetired || !worker.instances[legacy].retired {
		t.Fatalf("default network upgrade did not replace the networkless golden: %s %+v", name, slot(legacy))
	}
	var oldChild warmChild
	if err := json.Unmarshal([]byte(old.childJSON.String), &oldChild); err != nil || !worker.instances[oldChild.Target.InstanceID].retired {
		t.Fatalf("networkless child survived retirement: %+v %v", oldChild.Target, err)
	}
	if worker.lookups == 0 || slot(name).ready != "" {
		t.Fatal("closed network gate did not block publication")
	}
	lease.Gate = "open"
	worker.attachment.NetworkID = "other-network"
	tick(20)
	if slot(name).ready != "" {
		t.Fatal("published attachment on a different network passed readiness")
	}
	worker.attachment.NetworkID = network.NetworkID
	tick(35)
	prepared := slot(name)
	var child warmChild
	if err := json.Unmarshal([]byte(prepared.childJSON.String), &child); err != nil || prepared.ready == "" ||
		child.Ready == nil || !child.NetworkPublished || child.Ready.Observation.GuestIdentity == nil {
		t.Fatalf("unpublished network child: %+v %v", child, err)
	}
	if _, err := e.DB.DB().ExecContext(ctx, `UPDATE meta SET settings_json=json_set(settings_json,'$.default_network_id','missing')`); err != nil {
		t.Fatal(err)
	}
	if err := e.maintainWarmPool(ctx); err == nil || slot(name).claim != "" || slot(name).ready != "" {
		t.Fatalf("unresolved topology retained a claimable child or retired its source: %v", err)
	}
	if _, err := e.DB.DB().ExecContext(ctx, `UPDATE meta SET settings_json=json_remove(settings_json,'$.default_network_id')`); err != nil {
		t.Fatal(err)
	}
	tick(1)
	if slot(name).ready != prepared.ready {
		t.Fatal("restoring the default lost the existing child")
	}
	worker.lookupErr = rt.ErrUnavailable
	tick(1)
	if slot(name).ready != "" {
		t.Fatal("child remained claimable after losing the network witness")
	}
	worker.lookupErr = nil
	tick(8)
	if slot(name).ready != prepared.ready {
		t.Fatal("network revalidation did not recover the original child")
	}
	accept := func(name string, net *rt.LaunchNetwork) registry.Operation {
		t.Helper()
		request := Create{Name: name, TemplateID: tpl.ID, BootMode: rt.BootSystem, Start: true, Network: net}
		request.Resources.CPUs, request.Resources.Memory = profile.CPUCount, profile.MemoryMiB
		op, _, err := e.DB.Accept(ctx, registry.AcceptRequest{Kind: "create", OrganizationID: lifecycleFixtureOrganization(t, ctx, e.DB, owner), Name: name, Key: name, Scope: "POST /v1/machines",
			PrincipalID: owner, Epoch: ctl.ControlEpoch, TemplateID: tpl.ID, DesiredPower: "running",
			RuntimeInstanceID: route.InstanceID, Request: JSON(request), ClaimWarm: e.ClaimWarmCreate,
			AdmitRuntime: func(rt.BundleRoute, string) error { return nil }})
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	other, fixed, domain, subnet := network, network, network, network
	other.NetworkID, fixed.Mode, domain.RouteDomainID, subnet.CIDR = "other", rt.FixedInternalNetwork, "other-domain", "10.204.0.0/24"
	for label, n := range map[string]*rt.LaunchNetwork{"no-network": nil, "other-network": &other, "fixed": &fixed, "domain": &domain, "subnet": &subnet} {
		if hit := accept(label, n); hit.State != registry.Queued {
			t.Fatalf("%s consumed a ready child: %+v", label, hit)
		}
	}
	// A name alone is insufficient if the stored launch and its prefix disagree.
	if _, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET launch_json=json_set(launch_json,'$.parameters.network.cidr',?) WHERE name=?`, subnet.CIDR, name); err != nil {
		t.Fatal(err)
	}
	if accept("stale-launch", &network).State != registry.Queued {
		t.Fatal("claimed a launch with the wrong CIDR")
	}
	if _, err := e.DB.DB().ExecContext(ctx, "UPDATE warm_pool_slots SET launch_json=? WHERE name=?", prepared.launchJSON, name); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.DB().ExecContext(ctx, `
		INSERT INTO organizations(id,name,created_at) VALUES('other-org','Other organization',0);
		INSERT INTO environment_entries(organization_id,scope,name,kind,value,version,updated_at)
			VALUES('other-org','global','OTHER_SETTING','env','fixture',1,0)`); err != nil {
		t.Fatal(err)
	}
	lookups := worker.lookups
	hit := accept("native-default", &network)
	machine, err := e.DB.GetMachine(ctx, hit.MachineID)
	if err != nil || hit.State != registry.Dispatching || hit.Stage != "warm_organization_network" || machine.CurrentBinding != nil {
		t.Fatalf("warm stock escaped before its Worker policy was applied: %s/%s, binding %+v, %v", hit.State, hit.Stage, machine.CurrentBinding, err)
	}
	worker.receiptName = "stock.machine.private"
	if err := e.drive(ctx, hit); !errors.Is(err, registry.ErrStaleObservation) {
		t.Fatalf("wrong DNS receipt was accepted: %v", err)
	}
	machine, err = e.DB.GetMachine(ctx, hit.MachineID)
	if err != nil || machine.CurrentBinding != nil {
		t.Fatalf("warm stock published without its requested DNS name: %+v, %v", machine.CurrentBinding, err)
	}
	hit, err = e.DB.GetOperation(ctx, hit.ID)
	if err != nil || hit.State != registry.Dispatching || hit.Stage != "warm_organization_network" {
		t.Fatalf("warm stock reservation was lost after the wrong DNS receipt: %s/%s, %v", hit.State, hit.Stage, err)
	}
	worker.receiptName = ""
	if err := e.drive(ctx, hit); err != nil {
		t.Fatal(err)
	}
	hit, err = e.DB.GetOperation(ctx, hit.ID)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Path    string `json:"launch_path"`
		ChildOp string `json:"warm_child_operation_id"`
	}
	if json.Unmarshal(hit.Result, &result) != nil || result.Path != "warm_pool" || result.ChildOp != child.Ready.OperationID ||
		hit.State != registry.Succeeded || hit.RuntimeName != child.Target.InstanceID || worker.lookups != lookups {
		t.Fatalf("claim did not transfer the prepared child directly: %+v", hit)
	}
	machine, err = e.DB.GetMachine(ctx, hit.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	var spec Create
	var health struct {
		NetworkIdentity string `json:"network_identity"`
	}
	b := machine.CurrentBinding
	if b == nil || b.ExecutionRef() != child.Ready.Observation.Execution.ExecutionRef || json.Unmarshal(b.Health, &health) != nil ||
		health.NetworkIdentity != "published" || json.Unmarshal(machine.Spec, &spec) != nil || spec.Network == nil || *spec.Network != network {
		t.Fatalf("incorrect machine network or binding: %s %+v", machine.Spec, b)
	}
	policy, err := e.DB.MachineNetworkPolicy(ctx, machine.ID)
	if err != nil || len(policy.Networks) != 0 || policy.Status != "applied" {
		t.Fatalf("unexpected network membership policy: %+v %v", policy, err)
	}
	expected := workerclient.Execution{InstanceID: b.RuntimeInstanceObjectID, IncarnationID: b.IncarnationID, Epoch: b.ExecutionEpoch}
	witness := worker.membership
	if witness.Expected != expected || witness.Membership.Isolated || len(witness.Membership.Networks) != 1 ||
		!strings.HasPrefix(witness.Membership.Networks[0], "org-") {
		t.Fatalf("Worker did not apply the organization default to the claimed execution: %+v", witness)
	}
	if worker.dns.Expected != expected || worker.dns.Name != "native-default.machine.private" {
		t.Fatalf("Worker did not name the claimed execution: %+v", worker.dns)
	}
	if _, err := e.DB.DB().ExecContext(ctx, `UPDATE meta SET settings_json=json_set(settings_json,'$.default_network_mode','fixed_internal')`); err != nil {
		t.Fatal(err)
	}
	tick(10)
	slots, err := e.warmSlots(ctx)
	if err != nil || len(slots) != 2 || slots[name].claim != warmSlotRetired || worker.instances[child.Target.InstanceID].retired {
		t.Fatalf("switch to fixed mode failed to retire only the private golden: %+v %v", slots, err)
	}
}
