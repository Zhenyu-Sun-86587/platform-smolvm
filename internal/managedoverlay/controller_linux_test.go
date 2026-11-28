package managedoverlay

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

const bundle = "bundle"

type overlayEndpoint struct {
	status      wc.OverlayStatus
	attachments map[wc.Execution]wc.NetworkAttachment
	last        wc.OverlaySnapshot
	statusErr   error
}

func (e *overlayEndpoint) OverlayStatus(context.Context, wc.OverlayStatusRequest) (wc.OverlayStatus, error) {
	return e.status, e.statusErr
}

func (e *overlayEndpoint) ApplyOverlaySnapshot(_ context.Context, snapshot wc.OverlaySnapshot) (wc.OverlayReceipt, error) {
	e.last = snapshot
	e.status.Revision = snapshot.Revision
	e.status.AcceptedRevision = snapshot.Revision
	return wc.OverlayReceipt{RouteDomainID: snapshot.RouteDomainID, Revision: snapshot.Revision}, nil
}

func (e *overlayEndpoint) LookupAttachment(_ context.Context, expected wc.Execution) (wc.NetworkAttachment, error) {
	attachment, ok := e.attachments[expected]
	if !ok {
		return wc.NetworkAttachment{}, rt.ErrNotFound
	}
	return attachment, nil
}

func (*overlayEndpoint) FenceTransferSource(context.Context, wc.OverlayFenceRequest) (wc.OverlaySourceFence, error) {
	return wc.OverlaySourceFence{}, rt.ErrUnsupported
}

func TestWithdrawalSurvivesRestartAndWaitsForExactTarget(t *testing.T) {
	ctx := context.Background()
	db := openOverlayTestRegistry(t)
	execSQL(t, db, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running,worker_id)
		VALUES('vm-a','vm-a','tpl',1,1,'running','{}','{}',0,'worker-a'),('vm-b','vm-b','tpl',1,1,'running','{}','{}',0,'worker-b');
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,worker_id,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch)
		VALUES('bind-a','vm-a',1,'vm-a','current','ns-a','spec','worker-a','runtime-a','bundle','instance-a','inc-a',7),
			('bind-b','vm-b',1,'vm-b','current','ns-b','spec','worker-b','runtime-b','bundle','instance-b','inc-b',5);
		UPDATE machines SET current_binding_id='bind-a' WHERE id='vm-a';
		UPDATE machines SET current_binding_id='bind-b' WHERE id='vm-b';
		INSERT INTO machine_network_memberships VALUES('vm-a',2,'["blue"]',2,'bind-a');`)
	source := wc.Execution{InstanceID: "instance-a", IncarnationID: "inc-a", Epoch: 7}
	peer := wc.Execution{InstanceID: "instance-b", IncarnationID: "inc-b", Epoch: 5}
	target := wc.Execution{InstanceID: "instance-ab", IncarnationID: "inc-ab", Epoch: 8}
	sourceAttachment := overlayAttachment(source, "attach-a", "10.38.0.4", "a.private", 9, 2, rt.NativeNetwork, "open")
	peerAttachment := overlayAttachment(peer, "attach-b", "10.38.0.130", "b.private", 2, 1, rt.NativeNetwork, "open")
	targetAttachment := overlayAttachment(target, "attach-ab", "10.38.0.4", "a.private", 17, 2, rt.NativeNetwork, "closed")

	cidr := netip.MustParsePrefix("10.38.0.0/24")
	definition := config.ManagedRouteDomain{ID: "room", NetworkID: "private-room", CIDR: cidr, Members: []config.ManagedRouteMember{
		{WorkerID: "worker-a", RuntimeInstanceID: "runtime-a", AllocationCIDR: netip.MustParsePrefix("10.38.0.0/25")},
		{WorkerID: "worker-b", RuntimeInstanceID: "runtime-b", AllocationCIDR: netip.MustParsePrefix("10.38.0.128/25")},
	}}
	endpoints := map[string]*overlayEndpoint{"worker-a": {attachments: map[wc.Execution]wc.NetworkAttachment{source: sourceAttachment}},
		"worker-b": {attachments: map[wc.Execution]wc.NetworkAttachment{peer: peerAttachment, target: targetAttachment}}}
	for _, member := range definition.Members {
		other := "worker-a"
		if member.WorkerID == other {
			other = "worker-b"
		}
		endpoints[member.WorkerID].status = wc.OverlayStatus{Configured: true, Ready: true, WorkerID: member.WorkerID, CIDR: cidr,
			RouteDomainID: definition.ID, NetworkID: definition.NetworkID, AllocationCIDR: member.AllocationCIDR, PeerWorkerIDs: []string{other}}
	}
	newController := func() *Controller {
		c, err := New(db, []config.ManagedRouteDomain{definition}, func(member config.ManagedRouteMember) Endpoint {
			return endpoints[member.WorkerID]
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	publish := func(c *Controller) {
		t.Helper()
		if err := c.publishRoutes(ctx, c.domains[definition.ID], "", nil); err != nil {
			t.Fatal(err)
		}
	}
	c := newController()
	publish(c)
	checkPublishedRoutes(t, endpoints, "vm-a", "vm-b")
	before := endpoints["worker-a"].last.Revision
	// Wrong label revision and fixed-internal claims are excluded.
	peerAttachment.Lease.Attachment.Mode = rt.FixedInternalNetwork
	endpoints["worker-b"].attachments[peer] = peerAttachment
	execSQL(t, db, `UPDATE machine_network_memberships SET policy_revision=3 WHERE machine_id='vm-a'`)
	publish(c)
	checkPublishedRoutes(t, endpoints)
	execSQL(t, db, `UPDATE machine_network_memberships SET policy_revision=2 WHERE machine_id='vm-a'`)
	peerAttachment.Lease.Attachment.Mode = rt.NativeNetwork
	endpoints["worker-b"].attachments[peer] = peerAttachment

	tun := wc.NetworkTransfer{
		MachineID: "vm-a", SourceWorkerID: "worker-a", TargetWorkerID: "worker-b", ExpectedOwnerEpoch: 1,
		TargetExecutionEpoch: 8, AttachmentID: "attach-a", AttachmentRevision: 9, TargetAttachmentID: "attach-ab",
		TargetAttachmentRevision: 17, PolicyRevision: 2, MigrationID: "migration", NetworkMode: rt.NativeNetwork, RouteDomainID: "room",
		PrivateAddress: sourceAttachment.Lease.Attachment.Address, GuestAddress: sourceAttachment.Lease.Attachment.GuestAddress,
		GuestGateway: sourceAttachment.Lease.Attachment.Gateway, GuestPrefix: 24, GuestMAC: sourceAttachment.Lease.Attachment.MAC,
	}
	fence := wc.OverlaySourceFence{Transfer: tun, MigrationID: tun.MigrationID, MachineID: tun.MachineID, SourceWorkerID: tun.SourceWorkerID,
		ExpectedOwnerEpoch: tun.ExpectedOwnerEpoch, SourceInstanceID: source.InstanceID, SourceIncarnationID: source.IncarnationID,
		SourceExecutionEpoch: source.Epoch, SourceAttachmentID: tun.AttachmentID, SourceAttachmentRevision: tun.AttachmentRevision,
		RouteDomainID: tun.RouteDomainID, PrivateAddress: tun.PrivateAddress}
	changed := tun
	changed.TargetAttachmentRevision++
	if err := c.WithdrawTransfer(ctx, changed, fence); !errors.Is(err, rt.ErrInvalid) {
		t.Fatalf("reused an exact fence for another target request: %v", err)
	}
	endpoints["worker-b"].statusErr = rt.ErrUnavailable
	if err := c.WithdrawTransfer(ctx, tun, fence); !errors.Is(err, rt.ErrUnavailable) {
		t.Fatalf("missing member must block owner transition, got %v", err)
	}
	if len(endpoints["worker-a"].last.Routes) != 0 {
		t.Fatal("withdrawn source remains announced on reachable member")
	}
	endpoints["worker-b"].statusErr = nil
	// A restarted Worker retains its accepted revision without any active route.
	endpoints["worker-b"].status.Revision = 0
	endpoints["worker-b"].status.AcceptedRevision = before + 100
	c = newController()
	publish(c)
	checkPublishedRoutes(t, endpoints, "vm-b")
	if revision := endpoints["worker-a"].last.Revision; revision <= before+100 {
		t.Fatalf("snapshot revision ignored the restarted Worker high water mark: %d <= %d", revision, before+100)
	}
	if err := c.WithdrawTransfer(ctx, tun, fence); err != nil {
		t.Fatalf("retry original withdrawal: %v", err)
	}

	// Simulate M13's future CAS in this fixture. Existing M11 must leave the
	// owner trigger intact, and a prepared but closed target stays absent.
	execSQL(t, db, `DROP TRIGGER machine_worker_immutable;
		UPDATE machines SET worker_id='worker-b',binding_generation=2,current_binding_id=NULL WHERE id='vm-a';
		UPDATE runtime_bindings SET status='retired' WHERE id='bind-a';
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,worker_id,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch)
		VALUES('bind-ab','vm-a',2,'vm-ab','current','ns-ab','spec','worker-b','runtime-b','bundle','instance-ab','inc-ab',8);
		UPDATE machines SET current_binding_id='bind-ab' WHERE id='vm-a';
		UPDATE machine_network_memberships SET applied_binding_id='bind-ab' WHERE machine_id='vm-a';`)
	publish(c)
	checkPublishedRoutes(t, endpoints, "vm-b")
	targetAttachment.Lease.Gate = "open"
	endpoints["worker-b"].attachments[target] = targetAttachment
	receipt := wc.NetworkTransferReceipt{Transfer: tun, State: "committed", ActivationRevision: 2, Published: true}
	if err := c.PublishTransfer(ctx, tun, receipt); err != nil {
		t.Fatal(err)
	}
	checkPublishedRoutes(t, endpoints, "vm-a", "vm-b")
	for _, endpoint := range endpoints {
		route := endpoint.last.Routes[0]
		if route.WorkerID != "worker-b" || route.Execution != target || route.OwnerEpoch != 2 ||
			route.PrivateAddress != tun.PrivateAddress || !slices.Equal(route.Networks, []string{"blue"}) {
			t.Fatalf("wrong route published after transfer: %+v", route)
		}
	}
	if err := c.WithdrawTransfer(ctx, tun, fence); !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("completed withdrawal can be replayed: %v", err)
	}

	peerAttachment.Lease.Attachment.Address = tun.PrivateAddress
	peerAttachment.Lease.Attachment.GuestAddress = tun.PrivateAddress
	endpoints["worker-b"].attachments[peer] = peerAttachment
	publish(c)
	checkPublishedRoutes(t, endpoints)
}

func checkPublishedRoutes(t *testing.T, endpoints map[string]*overlayEndpoint, want ...string) {
	t.Helper()
	for id, endpoint := range endpoints {
		var got []string
		for _, route := range endpoint.last.Routes {
			got = append(got, route.MachineID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("Worker %s published %v, want %v", id, got, want)
		}
	}
}

func openOverlayTestRegistry(t *testing.T) *registry.Store {
	t.Helper()
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var migrationApplied bool
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='managed_route_overlay_revisions')`).Scan(&migrationApplied); err != nil {
		t.Fatal(err)
	}
	if !migrationApplied {
		raw, err := os.ReadFile("../../migrations/pending/managed_route_overlay.sql")
		if err != nil {
			t.Fatal(err)
		}
		execSQL(t, db, string(raw))
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "tpl", Name: "base", Version: 1, ImageDigest: "image"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		route := rt.BundleRoute{WorkerID: "worker-" + id, InstanceID: "runtime-" + id, LocalInstanceID: "serve-" + id, BundleID: bundle}
		if err := db.RegisterWorker(ctx, registry.Worker{ID: route.WorkerID, Name: route.WorkerID}); err != nil {
			t.Fatal(err)
		}
		if err := db.RegisterRuntime(ctx, route, "/run/test/serve.sock", json.RawMessage(`{"contracts":{"state_reader_id":"reader"}}`)); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func execSQL(t *testing.T, db *registry.Store, sql string) {
	t.Helper()
	if _, err := db.DB().Exec(sql); err != nil {
		t.Fatal(err)
	}
}

func overlayAttachment(execution wc.Execution, id, address, dns string, revision, policy int64, mode, gate string) wc.NetworkAttachment {
	a := wc.NetworkAttachment{NetworkID: "private-room", DNSName: dns, PolicyRevision: policy}
	a.Lease.Execution = execution
	a.Lease.Bundle, a.Lease.Revision, a.Lease.State, a.Lease.Gate = bundle, revision, "attached", gate
	a.Lease.Attachment.ID, a.Lease.Attachment.RouteDomain, a.Lease.Attachment.Mode = id, "room", mode
	a.Lease.Attachment.Address = netip.MustParseAddr(address)
	a.Lease.Attachment.GuestAddress = a.Lease.Attachment.Address
	a.Lease.Attachment.Gateway, a.Lease.Attachment.Prefix, a.Lease.Attachment.MAC = netip.MustParseAddr("10.38.0.1"), 24, [6]uint8{2, 0, 0, 0, 0, 4}
	return a
}
