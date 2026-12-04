package managedoverlay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

const bundle = "bundle"

func TestOverlayWorkerCapabilitiesPreserveExistingRoutes(t *testing.T) {
	routes := []wc.OverlayRoute{
		{MachineID: "ordinary", DNSName: "original.private", MachineDNSName: "web.machine.private"},
		{MachineID: "isolated", Isolated: true, DNSName: "isolated.private", MachineDNSName: "db.machine.private"},
	}
	old := overlayRoutesForWorker(routes, wc.OverlayStatus{})
	if len(old) != 1 || old[0].DNSName != "original.private" || old[0].MachineDNSName != "" {
		t.Fatalf("older Worker received the wrong routes: %+v", old)
	}
	justIsolated := overlayRoutesForWorker(routes, wc.OverlayStatus{IsolatedMembership: true})
	if len(justIsolated) != 2 || !justIsolated[1].Isolated || justIsolated[1].MachineDNSName != "" {
		t.Fatalf("Worker with isolation received the wrong routes: %+v", justIsolated)
	}
	all := overlayRoutesForWorker(routes, wc.OverlayStatus{IsolatedMembership: true, MachineDNSNames: true})
	if len(all) != len(routes) || all[0].MachineDNSName != "web.machine.private" || all[1].MachineDNSName != "db.machine.private" {
		t.Fatalf("current Worker lost any of its routes: %+v", all)
	}
}

type overlayEndpoint struct {
	mu          sync.Mutex
	lookups     int
	status      wc.OverlayStatus
	attachments map[wc.Execution]wc.NetworkAttachment
	last        wc.OverlaySnapshot
	statusErr   error
}

func (e *overlayEndpoint) OverlayStatus(context.Context, wc.OverlayStatusRequest) (wc.OverlayStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.status, e.statusErr
}

func (e *overlayEndpoint) ApplyOverlaySnapshot(_ context.Context, snapshot wc.OverlaySnapshot) (wc.OverlayReceipt, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.last = snapshot
	e.status.Revision = snapshot.Revision
	e.status.AcceptedRevision = snapshot.Revision
	return wc.OverlayReceipt{RouteDomainID: snapshot.RouteDomainID, Revision: snapshot.Revision}, nil
}

func (e *overlayEndpoint) LookupAttachment(_ context.Context, expected wc.Execution) (wc.NetworkAttachment, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lookups++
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
		if err := c.publishRoutes(ctx, c.domains[definition.ID], false, "", nil, nil); err != nil {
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

func openOverlayTestRegistry(t testing.TB) *registry.Store {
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

func execSQL(t testing.TB, db *registry.Store, sql string) {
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

func proofFixture(t testing.TB, size int) (*registry.Store, config.ManagedRouteDomain, map[string]*overlayEndpoint) {
	t.Helper()
	db := openOverlayTestRegistry(t)
	cidr := netip.MustParsePrefix("10.38.0.0/24")
	definition := config.ManagedRouteDomain{ID: "room", NetworkID: "private-room", CIDR: cidr}
	endpoints := make(map[string]*overlayEndpoint)
	for i, id := range []string{"a", "b"} {
		other := []string{"b", "a"}[i]
		member := config.ManagedRouteMember{WorkerID: "worker-" + id, RuntimeInstanceID: "runtime-" + id,
			AllocationCIDR: netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 38, 0, uint8(i * 128)}), 25)}
		definition.Members = append(definition.Members, member)
		endpoints[member.WorkerID] = &overlayEndpoint{
			status: wc.OverlayStatus{Configured: true, Ready: true, WorkerID: member.WorkerID, CIDR: cidr,
				RouteDomainID: definition.ID, NetworkID: definition.NetworkID, AllocationCIDR: member.AllocationCIDR,
				PeerWorkerIDs: []string{"worker-" + other}, AttachmentStateDigest: proofDigest(id + "-session")},
			attachments: make(map[wc.Execution]wc.NetworkAttachment),
		}
	}
	for i := range size {
		id := fmt.Sprintf("vm-%03d", i)
		worker := definition.Members[i%2]
		binding, execution := "binding-"+id, wc.Execution{InstanceID: "instance-" + id, IncarnationID: "incarnation-" + id, Epoch: 7}
		execSQL(t, db, fmt.Sprintf(`INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running,worker_id)
			VALUES('%[1]s','%[1]s','tpl',1,1,'running','{}','{}',0,'%[2]s');
			INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,worker_id,runtime_instance_id,
				runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch)
			VALUES('%[3]s','%[1]s',1,'%[1]s','current','ns-%[1]s','spec','%[2]s','%[4]s','bundle','%[5]s','%[6]s',7);
			UPDATE machines SET current_binding_id='%[3]s' WHERE id='%[1]s';`,
			id, worker.WorkerID, binding, worker.RuntimeInstanceID, execution.InstanceID, execution.IncarnationID))
		address := netip.AddrFrom4([4]byte{10, 38, 0, uint8(i/2 + 4 + i%2*128)}).String()
		endpoints[worker.WorkerID].attachments[execution] = overlayAttachment(execution, "attach-"+id,
			address, id+".private", 7, 1, rt.NativeNetwork, "open")
	}
	return db, definition, endpoints
}

func proofDigest(state string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(state)))
}

func proofController(t testing.TB, db *registry.Store, definition config.ManagedRouteDomain, endpoints map[string]*overlayEndpoint) *Controller {
	t.Helper()
	controller, err := New(db, []config.ManagedRouteDomain{definition}, func(member config.ManagedRouteMember) Endpoint {
		return endpoints[member.WorkerID]
	})
	if err != nil {
		t.Fatal(err)
	}
	return controller
}

func TestOverlayProofCacheRequiresExactWorkerAndRegistryScope(t *testing.T) {
	ctx := t.Context()
	db, definition, endpoints := proofFixture(t, 2)
	a, b := endpoints["worker-a"], endpoints["worker-b"]
	c := proofController(t, db, definition, endpoints)
	d := c.domains[definition.ID]
	publish := func(wantA, wantB int, want ...string) {
		t.Helper()
		if err := c.publishRoutes(ctx, d, false, "", nil, nil); err != nil {
			t.Fatal(err)
		}
		checkPublishedRoutes(t, endpoints, want...)
		if a.lookups != wantA || b.lookups != wantB {
			t.Fatalf("proof lookups: got %d,%d want %d,%d", a.lookups, b.lookups, wantA, wantB)
		}
	}
	publish(1, 1, "vm-000", "vm-001")
	publish(1, 1, "vm-000", "vm-001")
	for execution, attachment := range a.attachments {
		attachment.Lease.Revision++
		a.attachments[execution] = attachment
	}
	a.status.AttachmentStateDigest = proofDigest("a-new-lease")
	publish(2, 1, "vm-000", "vm-001")
	if a.last.Routes[0].AttachmentRevision != 8 {
		t.Fatalf("old attachment revision republished: %+v", a.last.Routes[0])
	}
	for execution, attachment := range a.attachments {
		attachment.Lease.Gate = "closed"
		a.attachments[execution] = attachment
	}
	a.status.AttachmentStateDigest = proofDigest("a-fenced")
	publish(3, 1, "vm-001")
	// Empty proof state from an old Worker always re-reads attachments.
	b.status.AttachmentStateDigest = ""
	publish(4, 2, "vm-001")
	publish(5, 3, "vm-001")
	b.status.AttachmentStateDigest = proofDigest("new-b-broker")
	publish(6, 4, "vm-001")
	// A Platform restart has no proof cache, despite identical Worker state.
	c = proofController(t, db, definition, endpoints)
	d = c.domains[definition.ID]
	publish(7, 5, "vm-001")
}

func TestOverlayStaleOutOfLockPlanCannotReplaceNewerPublication(t *testing.T) {
	ctx := t.Context()
	db, definition, endpoints := proofFixture(t, 2)
	c := proofController(t, db, definition, endpoints)
	d := c.domains[definition.ID]
	old, err := c.preparePublication(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO machine_network_memberships VALUES('vm-000',2,'["blue"]',1,'binding-vm-000')`)
	if err := c.submitPublication(ctx, d, old, "", nil, nil); !errors.Is(err, errPublicationChanged) {
		t.Fatalf("candidate registry change did not block stale submission: %v", err)
	}
	if endpoints["worker-a"].last.Revision != 0 {
		t.Fatal("stale plan sent a snapshot")
	}
	beforeNewer, err := c.preparePublication(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.publishRoutes(ctx, d, true, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.submitPublication(ctx, d, beforeNewer, "", nil, nil); !errors.Is(err, errPublicationChanged) {
		t.Fatalf("a delayed probe can overwrite a newer publication: %v", err)
	}
	checkPublishedRoutes(t, endpoints, "vm-001")
}

func TestOverlayPriorityDoesNotStarveRefreshOrKeepCancelledWaiters(t *testing.T) {
	var scheduler publicationScheduler
	ctx := t.Context()
	if err := scheduler.lock(ctx, false); err != nil {
		t.Fatal(err)
	}
	type acquisition struct {
		name    string
		release chan struct{}
	}
	granted := make(chan acquisition, 8)
	errorsCh := make(chan error, 8)
	var waiters sync.WaitGroup
	enqueue := func(ctx context.Context, transfer bool, name string, expected int) {
		t.Helper()
		waiters.Go(func() {
			if err := scheduler.lock(ctx, transfer); err != nil {
				errorsCh <- err
				return
			}
			release := make(chan struct{})
			granted <- acquisition{name, release}
			<-release
			scheduler.unlock()
		})
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			scheduler.mu.Lock()
			queued := len(scheduler.waiters)
			scheduler.mu.Unlock()
			if queued == expected {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("waiter %s was not queued", name)
	}
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	enqueue(ctx, false, "refresh", 1)
	enqueue(cancelled, true, "cancelled-transfer", 2)
	enqueue(ctx, true, "first", 3)
	enqueue(ctx, true, "second", 4)
	enqueue(ctx, true, "third", 5)
	enqueue(ctx, true, "fourth", 6)
	cancel()
	select {
	case err := <-errorsCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter retained the queue")
	}
	scheduler.unlock()
	for _, want := range []string{"first", "second", "third", "refresh", "fourth"} {
		select {
		case next := <-granted:
			close(next.release)
			if next.name != want {
				t.Errorf("scheduled %s before %s", next.name, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("waiter %s starved", want)
		}
	}
	waiters.Wait()
}

func BenchmarkOverlayProofCache(b *testing.B) {
	for _, count := range []int{1, 32, 96} {
		for _, cached := range []bool{false, true} {
			b.Run(fmt.Sprintf("routes=%d/cached=%t", count, cached), func(b *testing.B) {
				db, definition, endpoints := proofFixture(b, count)
				if !cached {
					for _, endpoint := range endpoints {
						endpoint.status.AttachmentStateDigest = ""
					}
				}
				c := proofController(b, db, definition, endpoints)
				d := c.domains[definition.ID]
				if err := c.publishRoutes(b.Context(), d, false, "", nil, nil); err != nil {
					b.Fatal(err)
				}
				lookups := func() int { return endpoints["worker-a"].lookups + endpoints["worker-b"].lookups }
				before := lookups()
				for b.Loop() {
					if err := c.publishRoutes(b.Context(), d, false, "", nil, nil); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(lookups()-before)/float64(b.N), "lookups/op")
			})
		}
	}
}
