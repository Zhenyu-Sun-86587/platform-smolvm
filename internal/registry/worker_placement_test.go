package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type placementFixture struct {
	db                               *registry.Store
	path, actor, epoch, organization string
}

func placementDB(t *testing.T) placementFixture {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "platform.db")
	db, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	owner, err := auth.New(db).Bootstrap(ctx, "owner", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "template", Name: "System", Version: 1, ImageDigest: "example@sha256:test"}); err != nil {
		t.Fatal(err)
	}
	org, err := db.CurrentOrganization(ctx, owner.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return placementFixture{db, path, owner.ID, control.ControlEpoch, org.ID}
}

func (f placementFixture) worker(t *testing.T, name string) placement.Sample {
	t.Helper()
	ctx := context.Background()
	if err := f.db.RegisterWorker(ctx, registry.Worker{ID: name, Name: name}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.EnrollWorker(ctx, registry.WorkerEnrollment{WorkerID: name, Generation: 1, Authority: f.epoch, CertificateFingerprint: "certificate-" + name}); err != nil {
		t.Fatal(err)
	}
	route := rt.BundleRoute{WorkerID: name, InstanceID: "global-" + name, LocalInstanceID: "serve", BundleID: "bundle"}
	if err := f.db.RegisterRuntime(ctx, route, "unix:/run/serve.sock", json.RawMessage(`{"contracts":{"state_reader_id":"reader"}}`)); err != nil {
		t.Fatal(err)
	}
	return placement.Sample{
		WorkerID: name, ControlEpoch: f.epoch, EnrollmentGeneration: 1, Reconciled: true,
		Session:  placement.Session{HostBootID: "boot-" + name, BrokerSessionID: "broker-" + name, NodeSessionID: "node-" + name},
		Sequence: 1, QueryNonce: "query-1", Source: placement.SourceWorkerBudget,
		Budget:   placement.Budget{Capacity: placement.Resources{VCPUs: 8, MemoryMiB: 8 * 1024, StorageBytes: 1 << 38, HeavySlots: 2}},
		Pressure: &placement.Pressure{AvailableMemoryMiB: 8 * 1024, DiskFreeBytes: 1 << 38},
		Profiles: []placement.RuntimeProfile{{RuntimeInstanceID: route.InstanceID, LocalInstanceID: route.LocalInstanceID, BundleID: route.BundleID,
			Reader: "reader", Architecture: "x86_64", Hypervisor: "kvm", RuntimeProcessID: "serve-process", Ready: true,
			Capabilities: []string{rt.SystemBootCapability}, Artifacts: []string{"image"}}},
	}
}

func savePlacementSample(t *testing.T, db *registry.Store, sample placement.Sample) {
	t.Helper()
	if err := db.RecordWorkerSample(context.Background(), sample, queryFor(sample)); err != nil {
		t.Fatal(err)
	}
}

func queryFor(sample placement.Sample) placement.Query {
	started := time.Now()
	return placement.Query{Nonce: sample.QueryNonce, StartedAt: started, CompletedAt: time.Now()}
}

func (f placementFixture) request(key string) registry.AcceptRequest {
	return registry.AcceptRequest{OrganizationID: f.organization, PrincipalID: f.actor, PrincipalScope: []byte(`{"access":"manage"}`), Epoch: f.epoch,
		Key: key, Scope: "POST /v1/machines", Kind: "create", Name: key, TemplateID: "template", Request: []byte(`{"start":true}`),
		Placement: &placement.Request{Mode: placement.Auto, Architecture: "x86_64", Hypervisor: "kvm", Reader: "reader",
			Capabilities: []string{rt.SystemBootCapability}, ArtifactDigest: "image",
			Resources: placement.Resources{VCPUs: 2, MemoryMiB: 6 * 1024, HeavySlots: 1},
			Headroom:  placement.Resources{MemoryMiB: 256}},
		AdmitRuntime: func(rt.BundleRoute, string) error { return nil },
	}
}

func TestPlacementSerializesAcceptAndHolds(t *testing.T) {
	f := placementDB(t)
	savePlacementSample(t, f.db, f.worker(t, "a"))
	ctx := context.Background()
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, key := range []string{"first", "second"} {
		wg.Go(func() {
			_, _, err := f.db.Accept(ctx, f.request(key))
			results <- err
		})
	}
	wg.Wait()
	close(results)
	var accepted, rejected int
	for err := range results {
		switch {
		case err == nil:
			accepted++
		case errors.Is(err, placement.ErrNoCandidate):
			rejected++
		default:
			t.Fatal(err)
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("accepted=%d rejected=%d", accepted, rejected)
	}
	savePlacementSample(t, f.db, f.worker(t, "b"))
	op, _, err := f.db.Accept(ctx, f.request("third"))
	if err != nil || op.WorkerID != "b" || op.RuntimeInstanceID != "global-b" {
		t.Fatalf("second Worker selection = %+v, %v", op, err)
	}
	machine, err := f.db.GetMachine(ctx, op.MachineID)
	if err != nil || machine.WorkerID != "b" || !json.Valid(machine.Spec) {
		t.Fatalf("persisted placement = %+v, %v", machine, err)
	}
	var spec map[string]any
	if err := json.Unmarshal(machine.Spec, &spec); err != nil || spec["runtime_instance_id"] != "global-b" {
		t.Fatalf("resolved create spec = %v, %v", spec, err)
	}
}

func TestPlacementUsesBrokerPressureAndSeparatesPhysicalFromLogicalCapacity(t *testing.T) {
	f := placementDB(t)
	a, b := f.worker(t, "a"), f.worker(t, "b")
	physical := placement.Resources{VCPUs: 4, MemoryMiB: 8192, StorageBytes: 1 << 30}
	storageFloor, storageAvailable := int64(64<<20), int64(128<<20)
	headroomA, headroomB := int64(1<<30), int64(512<<20)
	enabled := true // The configured effective memory cap may be below physical.
	for _, sample := range []*placement.Sample{&a, &b} {
		sample.Budget.Physical = &physical
		sample.Budget.StorageMinFreeBytes = &storageFloor
		sample.Budget.StorageAvailableBytes = &storageAvailable
		sample.Budget.MemoryOversubscribed = &enabled
		sample.Pressure = nil
	}
	a.Budget.Pressure = &placement.WorkerPressure{Level: placement.PressureSoft, HeadroomBytes: &headroomA}
	b.Budget.Pressure = &placement.WorkerPressure{Level: placement.PressureNormal, HeadroomBytes: &headroomB}
	savePlacementSample(t, f.db, a)
	savePlacementSample(t, f.db, b)
	req := f.request("thin-disks")
	req.Placement.Resources.StorageBytes = 2 << 30
	op, _, err := f.db.Accept(t.Context(), req)
	if err != nil || op.WorkerID != "b" {
		t.Fatalf("normal Worker with thin storage and enough startup headroom = %s, %v", op.WorkerID, err)
	}

	a.Sequence, a.QueryNonce = 2, "query-2"
	a.Budget.Pressure.Level = placement.PressureCritical
	b.Sequence, b.QueryNonce = 2, "query-2"
	diskFull := int64(32 << 20)
	b.Budget.StorageAvailableBytes = &diskFull
	savePlacementSample(t, f.db, a)
	savePlacementSample(t, f.db, b)
	_, _, err = f.db.Accept(t.Context(), f.request("blocked-resource"))
	var rejected *placement.Rejections
	if !errors.As(err, &rejected) || !rejected.Throttled() {
		t.Fatalf("physical refusal: %v", err)
	}
	rejection := func(worker string) placement.Rejection {
		t.Helper()
		i := slices.IndexFunc(rejected.Candidates, func(r placement.Rejection) bool { return r.WorkerID == worker })
		if i < 0 {
			t.Fatalf("missing %s from %+v", worker, rejected.Candidates)
		}
		return rejected.Candidates[i]
	}
	if a, b := rejection("a"), rejection("b"); a.Reason != "pressure_throttled" || a.PressureLevel != placement.PressureCritical ||
		b.Reason != "physical_storage_floor" || !slices.Equal(b.Dimensions, []string{"storage"}) {
		t.Fatalf("physical refusal diagnostics: %+v", rejected.Candidates)
	}

	a.Sequence, a.QueryNonce = 3, "query-3"
	a.Budget.Pressure.Level = placement.PressureNormal
	savePlacementSample(t, f.db, a)
	req = f.request("logical-cpu")
	req.Placement.Resources.VCPUs = 9
	_, _, err = f.db.Accept(t.Context(), req)
	if !errors.As(err, &rejected) || rejected.Throttled() {
		t.Fatalf("logical refusal diagnostics: %+v, %v", rejected, err)
	}
	if r := rejection("a"); r.Reason != "budget_insufficient" || !slices.Equal(r.Dimensions, []string{"vcpu"}) {
		t.Fatalf("logical refusal diagnostics: %+v", r)
	}
}

func TestPlacementMixedNodePressureCompatibility(t *testing.T) {
	for _, legacyPressure := range []*placement.Pressure{
		{AvailableMemoryMiB: 8 * 1024, DiskFreeBytes: 1 << 38, MemoryStalled: true, DiskStalled: true},
		nil,
	} {
		name := "legacy_host_psi"
		if legacyPressure == nil {
			name = "no_legacy_telemetry"
		}
		t.Run(name, func(t *testing.T) {
			f := placementDB(t)
			legacy, modern := f.worker(t, "legacy"), f.worker(t, "modern")
			legacy.Pressure = legacyPressure
			modern.Budget.Physical = &modern.Budget.Capacity
			storage, floor, headroom := int64(1<<38), int64(64<<20), int64(8<<30)
			modern.Budget.StorageAvailableBytes, modern.Budget.StorageMinFreeBytes = &storage, &floor
			modern.Budget.Pressure = &placement.WorkerPressure{Level: placement.PressureHigh, HeadroomBytes: &headroom}
			savePlacementSample(t, f.db, legacy)
			savePlacementSample(t, f.db, modern)

			op, _, err := f.db.Accept(t.Context(), f.request("legacy-fallback"))
			if err != nil || op.WorkerID != legacy.WorkerID {
				t.Fatalf("legacy Worker should supply its available logical capacity: %+v, %v", op, err)
			}
			req := f.request("modern-throttled")
			req.Placement.Mode, req.Placement.WorkerID = placement.Pinned, modern.WorkerID
			_, _, err = f.db.Accept(t.Context(), req)
			var reasons *placement.Rejections
			if !errors.As(err, &reasons) || !reasons.Throttled() || !slices.ContainsFunc(reasons.Candidates, func(r placement.Rejection) bool {
				return r.WorkerID == modern.WorkerID && r.Reason == "pressure_throttled" && r.PressureLevel == placement.PressureHigh
			}) {
				t.Fatalf("current Worker pressure must throttle: %v", err)
			}

			modern.Sequence, modern.QueryNonce = 2, "query-2"
			modern.Budget.Pressure.Level = placement.PressureNormal
			savePlacementSample(t, f.db, modern)
			op, _, err = f.db.Accept(t.Context(), f.request("modern-normal"))
			if err != nil || op.WorkerID != modern.WorkerID {
				t.Fatalf("normal measured Worker should be eligible: %+v, %v", op, err)
			}

			_, _, err = f.db.Accept(t.Context(), f.request("held-budget"))
			if !errors.Is(err, placement.ErrNoCandidate) {
				t.Fatalf("an accepted hold must still debit legacy and current budgets: %v", err)
			}
		})
	}
}

func TestPlacementUnknownRechecksOriginalAndRequiresCausalBudget(t *testing.T) {
	f := placementDB(t)
	ctx := context.Background()
	a := f.worker(t, "a")
	savePlacementSample(t, f.db, a)
	savePlacementSample(t, f.db, f.worker(t, "b"))
	req := f.request("first")
	op, _, err := f.db.Accept(ctx, req)
	if err != nil || op.WorkerID != "a" {
		t.Fatalf("stable first placement = %+v, %v", op, err)
	}
	dispatch := registry.TransitionRequest{State: registry.Dispatching, Stage: "worker_launch", Dispatch: []byte(`{"launch":{"request_digest":"sha256:native"}}`)}
	if _, err := f.db.Transition(ctx, op.ID, dispatch); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Observing, Stage: "worker_launch", Effect: registry.EffectUnknown}); err != nil {
		t.Fatal(err)
	}
	assertPhase := func(want string) {
		t.Helper()
		r, err := f.db.GetPlacementReservation(ctx, op.ID)
		if err != nil || r.WorkerID != "a" || r.Phase != want {
			t.Fatalf("reservation = %+v, want %s, err=%v", r, want, err)
		}
	}
	assertPhase(placement.Unknown)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	f.db, err = registry.Open(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.db.Close() })
	control, err := f.db.Control(ctx)
	if err != nil || control.ControlEpoch != f.epoch {
		t.Fatalf("ordinary platform restart changed its control epoch: %+v, %v", control, err)
	}
	assertPhase(placement.Unknown)
	replay, replayed, err := f.db.Accept(ctx, req)
	if err != nil || !replayed || replay.ID != op.ID || replay.WorkerID != "a" {
		t.Fatalf("replay = %+v (%t), %v", replay, replayed, err)
	}
	req = f.request("pinned")
	req.Placement.Mode, req.Placement.WorkerID = placement.Pinned, "a"
	if _, _, err := f.db.Accept(ctx, req); !errors.Is(err, placement.ErrNoCandidate) {
		t.Fatalf("unknown reservation did not hold capacity: %v", err)
	}
	proof := placement.Admission{
		OperationID: op.ID, Attempt: 1, WorkerID: "a", RuntimeInstanceID: "global-a", BundleID: "bundle", ControlEpoch: f.epoch,
		EnrollmentGeneration: 1, Session: a.Session, NativeDigest: "sha256:native", ReceiptID: op.ID,
		Kind: "wake_demand_ack", ConfirmedThroughSequence: 2,
	}
	if err := f.db.RecordPlacementAdmission(ctx, proof); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("wake demand ack accepted: %v", err)
	}
	proof.Kind = placement.AdmissionOperation
	proof.WorkerID = "b"
	if err := f.db.RecordPlacementAdmission(ctx, proof); !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("accepted proof from different owner: %v", err)
	}
	proof.WorkerID = "a"
	if err := f.db.RecordPlacementAdmission(ctx, proof); err != nil {
		t.Fatal(err)
	}
	a.Sequence, a.QueryNonce = 2, "query-2"
	savePlacementSample(t, f.db, a)
	assertPhase(placement.Admitted)
	a.Sequence, a.QueryNonce = 3, "query-3"
	a.Budget.Allocated.MemoryMiB = 6 * 1024
	savePlacementSample(t, f.db, a)
	assertPhase(placement.Covered)
	req.Placement.Resources.MemoryMiB = 1024
	if _, _, err := f.db.Accept(ctx, req); err != nil {
		t.Fatalf("covered reservation was charged twice: %v", err)
	}
	old := a
	a.Session.BrokerSessionID, a.Sequence, a.QueryNonce = "restarted-broker", 1, "broker-restarted"
	savePlacementSample(t, f.db, a)
	assertPhase(placement.Unknown)
	old.Sequence, old.QueryNonce = 4, "query-retired"
	outOfOrder := placement.Query{Nonce: old.QueryNonce, StartedAt: time.Now().Add(-time.Second), CompletedAt: time.Now()}
	if err := f.db.RecordWorkerSample(ctx, old, outOfOrder); !errors.Is(err, registry.ErrStaleObservation) {
		t.Fatalf("accepted replay of retired broker sample: %v", err)
	}
	if err := f.db.RecordPlacementAdmission(ctx, proof); !errors.Is(err, registry.ErrStaleObservation) {
		t.Fatalf("accepted admission from retired broker session: %v", err)
	}
}

func TestPlacementReleasesOnlyConfirmedRetiredBinding(t *testing.T) {
	for _, tc := range []struct {
		name          string
		disposition   registry.SourceDisposition
		covered       bool
		expectedPhase string
	}{
		{"historical unknown reservation", registry.SourceExited, false, placement.Released},
		{"covered reservation after broker restart", registry.SourceExited, true, placement.Released},
		{"tombstone without exit evidence", "", true, placement.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := placementDB(t)
			ctx := context.Background()
			sample := f.worker(t, "a")
			sample.Budget.Capacity.HeavySlots = 1
			savePlacementSample(t, f.db, sample)
			create, _, err := f.db.Accept(ctx, f.request("retiring"))
			if err != nil {
				t.Fatal(err)
			}
			transition := func(id string, change registry.TransitionRequest) {
				t.Helper()
				if _, err := f.db.Transition(ctx, id, change); err != nil {
					t.Fatal(err)
				}
			}
			transition(create.ID, registry.TransitionRequest{State: registry.Dispatching, Stage: "worker_launch",
				Dispatch: []byte(`{"launch":{"request_digest":"sha256:native"}}`)})
			transition(create.ID, registry.TransitionRequest{State: registry.Observing, Stage: "worker_launch", Effect: registry.EffectUnknown})
			transition(create.ID, registry.TransitionRequest{State: registry.Succeeded, Stage: "completed", Effect: registry.EffectApplied, PromoteBinding: true})
			if tc.covered {
				proof := placement.Admission{OperationID: create.ID, Attempt: 1, WorkerID: "a", RuntimeInstanceID: "global-a",
					BundleID: "bundle", ControlEpoch: f.epoch, EnrollmentGeneration: 1, Session: sample.Session,
					Kind: placement.AdmissionOperation, NativeDigest: "sha256:native", ReceiptID: create.ID, ConfirmedThroughSequence: sample.Sequence}
				if err := f.db.RecordPlacementAdmission(ctx, proof); err != nil {
					t.Fatal(err)
				}
				sample.Sequence, sample.QueryNonce = 2, "covered"
				savePlacementSample(t, f.db, sample)
			}
			req := f.request("delete")
			req.Kind, req.MachineID, req.ExpectedGeneration, req.Placement = "delete", create.MachineID, 1, nil
			req.AdmitNative = func(registry.Binding, string) error { return nil }
			remove, _, err := f.db.Accept(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			transition(remove.ID, registry.TransitionRequest{State: registry.Dispatching, Stage: "worker_retirement", Dispatch: []byte(`{}`)})
			transition(remove.ID, registry.TransitionRequest{State: registry.Observing, Stage: "worker_retirement", Effect: registry.EffectUnknown})
			transition(remove.ID, registry.TransitionRequest{State: registry.Succeeded, Stage: "completed", Effect: registry.EffectApplied,
				MarkDeleted: true, SourceDisposition: tc.disposition})
			if tc.covered {
				sample.Session.BrokerSessionID, sample.Sequence = "restarted-broker", 1
			} else {
				sample.Sequence++
			}
			sample.QueryNonce = "after-retirement"
			savePlacementSample(t, f.db, sample)
			reservation, err := f.db.GetPlacementReservation(ctx, create.ID)
			if err != nil || reservation.Phase != tc.expectedPhase {
				t.Fatalf("reservation = %+v, want %s, err=%v", reservation, tc.expectedPhase, err)
			}
			_, _, err = f.db.Accept(ctx, f.request("replacement"))
			if tc.expectedPhase == placement.Released {
				if err != nil {
					t.Fatalf("retired binding still consumes Worker capacity: %v", err)
				}
			} else if !errors.Is(err, placement.ErrNoCandidate) {
				t.Fatalf("capacity released without an exit receipt: %v", err)
			}
		})
	}
}

func TestPinnedPlacementCannotOverrideOwnerOrReader(t *testing.T) {
	f := placementDB(t)
	ctx := context.Background()
	savePlacementSample(t, f.db, f.worker(t, "a"))
	savePlacementSample(t, f.db, f.worker(t, "b"))
	req := f.request("owner-conflict")
	req.Placement.Mode, req.Placement.WorkerID = placement.Pinned, "b"
	req.Placement.OwnerWorkerID = "a"
	assertExclusion := func(worker, reason string) {
		t.Helper()
		_, _, err := f.db.Accept(ctx, req)
		var rejected *placement.Rejections
		if !errors.As(err, &rejected) {
			t.Fatalf("placement should reject %s: %v", reason, err)
		}
		for _, candidate := range rejected.Candidates {
			if candidate.WorkerID == worker && candidate.Reason == reason {
				return
			}
		}
		t.Fatalf("missing %s exclusion: %+v", reason, rejected.Candidates)
	}
	assertExclusion("b", "owner_mismatch")
	req.Placement.WorkerID, req.Placement.Reader = "a", "another-reader"
	assertExclusion("a", "reader_incompatible")
	req.Placement.Reader, req.Placement.BundleID = "reader", "another-bundle"
	assertExclusion("a", "bundle_incompatible")
}

func TestKnownOnlyDrainBlocksAndRecoveryRequiresRebind(t *testing.T) {
	f := placementDB(t)
	ctx := context.Background()
	a := f.worker(t, "a")
	savePlacementSample(t, f.db, a)
	worker, err := f.db.GetWorker(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	cordon, err := f.db.SetWorkerMaintenance(ctx, "a", worker.Revision, "cordoned", "maintenance")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetWorkerMaintenance(ctx, "a", worker.Revision, "draining", "restart"); !errors.Is(err, registry.ErrRevision) {
		t.Fatalf("stale maintenance CAS: %v", err)
	}
	if err := f.db.CheckWorkerEntrance(ctx, "a", "start"); err != nil {
		t.Fatal(err)
	}
	drain, err := f.db.SetWorkerMaintenance(ctx, "a", cordon.Revision, "draining", "restart")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.CheckWorkerEntrance(ctx, "a", "access"); !errors.Is(err, registry.ErrWorkerMaintenance) {
		t.Fatalf("Drain does not gate access: %v", err)
	}
	proof := registry.WorkerMaintenanceEvidence{Coverage: registry.InventoryKnownOnly, GateMode: "draining", GateRevision: 2,
		ControlEpoch: f.epoch, Session: a.Session, BudgetSequence: a.Sequence, CollectorsActive: true, ExternalEntrancesClosed: true}
	drain, err = f.db.RecordWorkerMaintenanceEvidence(ctx, "a", drain.Revision, proof)
	if err != nil || drain.Phase != "draining_blocked" {
		t.Fatalf("known-only drain = %+v, %v", drain, err)
	}
	if _, err := f.db.SetWorkerMaintenance(ctx, "a", drain.Revision, "drained", "restart"); !errors.Is(err, registry.ErrWorkerMaintenance) {
		t.Fatalf("known-only permitted drained: %v", err)
	}
	if _, err := f.db.SetWorkerMaintenance(ctx, "a", drain.Revision, "decommissioned", "remove"); !errors.Is(err, registry.ErrWorkerMaintenance) {
		t.Fatalf("known-only permitted decommission: %v", err)
	}
	ctl, err := f.db.BeginRecovery(ctx, "restored database")
	if err != nil || ctl.ControlEpoch == f.epoch {
		t.Fatalf("recovery epoch = %+v, %v", ctl, err)
	}
	if _, err := f.db.SetMaintenance(ctx, false, ""); !errors.Is(err, registry.ErrMaintenance) {
		t.Fatalf("recovery completed without rebind: %v", err)
	}
	oldEnrollment := registry.WorkerEnrollment{WorkerID: "a", Generation: 1, Authority: f.epoch, CertificateFingerprint: "certificate-a"}
	if err := f.db.EnrollWorker(ctx, oldEnrollment); !errors.Is(err, registry.ErrControlEpoch) {
		t.Fatalf("old controller enrolled: %v", err)
	}
	newEnrollment := registry.WorkerEnrollment{WorkerID: "a", Generation: 2, Authority: ctl.ControlEpoch, CertificateFingerprint: "certificate-next"}
	if err := f.db.EnrollWorker(ctx, newEnrollment); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetMaintenance(ctx, false, ""); !errors.Is(err, registry.ErrMaintenance) {
		t.Fatalf("enrollment alone lifted recovery: %v", err)
	}
	a.EnrollmentGeneration, a.ControlEpoch, a.QueryNonce = 2, ctl.ControlEpoch, "fresh-authority"
	a.Session.NodeSessionID = "replacement-node-session"
	savePlacementSample(t, f.db, a)
	if err := f.db.ConfirmWorkerAuthority(ctx, registry.WorkerAuthorityProof{WorkerID: "a", ControlEpoch: ctl.ControlEpoch, EnrollmentGeneration: 2,
		Session: a.Session, BudgetSequence: a.Sequence, Coverage: registry.InventoryKnownOnly}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetMaintenance(ctx, false, ""); err != nil {
		t.Fatal(err)
	}
}

func (f placementFixture) hibernatedBinding(t *testing.T, worker string) registry.Binding {
	t.Helper()
	ctx := context.Background()
	req := f.request("source")
	req.Placement = nil
	req.RuntimeInstanceID = "global-" + worker
	req.Request = []byte(`{"resources":{"cpu_count":2,"memory_mib":6144}}`)
	op, _, err := f.db.Accept(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB().ExecContext(ctx, `UPDATE runtime_bindings SET status='current',
		runtime_instance_object_id='source', execution_epoch=1, incarnation_id='saved', power_state='hibernated',last_capture_id='capture'
		WHERE id=?`, op.BindingID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB().ExecContext(ctx, `UPDATE machines SET current_binding_id=?,binding_generation=1 WHERE id=?`, op.BindingID, op.MachineID); err != nil {
		t.Fatal(err)
	}
	b, err := f.db.GetBinding(ctx, op.BindingID)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIngressWakeDemandOnlyFoldsAfterPinnedRestoreAndNewBudget(t *testing.T) {
	f := placementDB(t)
	ctx := context.Background()
	a := f.worker(t, "a")
	a.Profiles[0].Capabilities = append(a.Profiles[0].Capabilities, rt.FullStateOperationCapability(rt.VMRestore))
	savePlacementSample(t, f.db, a)
	b := f.hibernatedBinding(t, "a")
	for _, id := range []string{"demand-a", "demand-b"} {
		if held, err := f.db.AdmitConnectionActivity(ctx, b, id, "test-principal", "{}", "test-session", rt.VMRestore, 1); !held || err != nil {
			t.Fatalf("wake ingress held=%t err=%v", held, err)
		}
		if err := f.db.ObserveAccessWakeDecision(ctx, id, "actual-restore", 1); err != nil {
			t.Fatal(err)
		}
	}
	checks, err := f.db.ListAccessWakeChecks(ctx, "a")
	if err != nil || len(checks) != 2 || checks[0].HoldID != checks[1].HoldID {
		t.Fatalf("same execution wake holds: %+v, %v", checks, err)
	}
	check := checks[0]
	req := f.request("another-large-request")
	if _, _, err := f.db.Accept(ctx, req); !errors.Is(err, placement.ErrNoCandidate) {
		t.Fatalf("WakeDemand acknowledgement dropped its hold: %v", err)
	}
	have := rt.OperationReceipt{OperationID: "actual-restore", Kind: "restore_target",
		RequestDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RouteID: "deep",
		InstanceID: "source", BundleDigest: "bundle", ExpectedExecutionEpoch: 1, Phase: "COMPLETED", Revision: 12,
		Execution:  &rt.ExecutionRef{InstanceID: "source", ExecutionEpoch: 2, IncarnationID: "fresh"},
		StatePoint: &rt.StatePointProgress{CaptureID: "capture", ActivationDecision: "commit", Stage: "released"}}
	if err := f.db.RecordAccessWakeAdmission(ctx, check, have, a, a.Sequence); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("same sequence folded Restore hold: %v", err)
	}
	a.Sequence, a.QueryNonce = 2, "budget_after_admission"
	a.Budget.Allocated.MemoryMiB = 6 * 1024
	savePlacementSample(t, f.db, a)
	wrong := have
	wrong.Kind = "launch"
	if err := f.db.RecordAccessWakeAdmission(ctx, check, wrong, a, 1); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("cold launch folded Hibernate wake hold: %v", err)
	}
	if err := f.db.RecordAccessWakeAdmission(ctx, check, have, a, 1); err != nil {
		t.Fatal(err)
	}
	checks, err = f.db.ListAccessWakeChecks(ctx, "a")
	if err != nil || len(checks) != 0 {
		t.Fatalf("covered WakeDemand still pending: %+v, %v", checks, err)
	}
	req.Placement.Resources.MemoryMiB = 1024
	if _, _, err := f.db.Accept(ctx, req); err != nil {
		t.Fatalf("same-session covered Restore charged twice: %v", err)
	}
}

func TestWorkerPolicyOverlayUsesCurrentDesiredRevisionOnReactivation(t *testing.T) {
	f := placementDB(t)
	ctx := context.Background()
	a := f.worker(t, "a")
	savePlacementSample(t, f.db, a)
	b := f.hibernatedBinding(t, "a")
	w, err := f.db.GetWorker(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	cordon, err := f.db.SetWorkerMaintenance(ctx, "a", w.Revision, "cordoned", "maintenance")
	if err != nil {
		t.Fatal(err)
	}
	drain, err := f.db.SetWorkerMaintenance(ctx, "a", cordon.Revision, "draining", "maintenance")
	if err != nil {
		t.Fatal(err)
	}
	overlay, managed, err := f.db.WorkerPolicyPlan(ctx, b)
	if err != nil || !managed || overlay.Effective.Wake != (rt.WakeConditions{}) ||
		!overlay.Effective.Activity.Leases || !overlay.Effective.Activity.Tasks {
		t.Fatalf("drain overlay = %+v, managed=%t, err=%v", overlay, managed, err)
	}
	if _, err := f.db.RecordWorkerPolicyOverlay(ctx, overlay, 5); err != nil {
		t.Fatal(err)
	}
	patch := []byte(`{"keep_running":true,"wake_conditions":{"allow_cold_start":true,"api_access":false}}`)
	if _, err := f.db.SetLifecycleDesired(ctx, b.MachineID, "user-policy", "override", overlay.DesiredRevision, 1, patch); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.RecordWorkerPolicyOverlay(ctx, overlay, 5); !errors.Is(err, registry.ErrRevision) {
		t.Fatalf("late overlay superseded current desired policy: %v", err)
	}
	active, err := f.db.SetWorkerMaintenance(ctx, "a", drain.Revision, "active", "maintenance complete")
	if err != nil || active.Phase != "activating" {
		t.Fatalf("desired active = %+v, %v", active, err)
	}
	activePlan, managed, err := f.db.WorkerPolicyPlan(ctx, b)
	if err != nil || !managed || activePlan.DesiredRevision != overlay.DesiredRevision+1 ||
		!activePlan.Effective.KeepRunning || !activePlan.Effective.Wake.ColdStart || activePlan.Effective.Wake.API {
		t.Fatalf("reactivation plan = %+v, %v", activePlan, err)
	}
	result, err := f.db.RecordWorkerPolicyOverlay(ctx, activePlan, 6)
	if err != nil || result.Applied == nil || *result.Applied != result.Desired {
		t.Fatalf("reactivated policy = %+v, %v", result, err)
	}
}

func TestFreshRetiredWorkerQuarantinesButOverlappingQueryDoesNot(t *testing.T) {
	f := placementDB(t)
	ctx := context.Background()
	first := f.worker(t, "a")
	start := time.Now().Add(-time.Second)
	q := func(report placement.Sample, began, ended time.Duration) placement.Query {
		return placement.Query{Nonce: report.QueryNonce, StartedAt: start.Add(began), CompletedAt: start.Add(ended)}
	}
	if err := f.db.RecordWorkerSample(ctx, first, q(first, 0, 10*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	next := first
	next.Session.NodeSessionID = "replacement"
	next.QueryNonce = "successor"
	if err := f.db.RecordWorkerSample(ctx, next, q(next, 20*time.Millisecond, 50*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	first.QueryNonce = "overlapping"
	first.Sequence = 2
	first.Reconciled = false
	if err := f.db.CheckWorkerSampleSession(ctx, first, q(first, 30*time.Millisecond, 60*time.Millisecond)); !errors.Is(err, registry.ErrStaleObservation) {
		t.Fatalf("in-flight old query did not resolve as stale: %v", err)
	}
	badNonce := q(first, 80*time.Millisecond, 100*time.Millisecond)
	badNonce.Nonce = "different-challenge"
	if err := f.db.CheckWorkerSampleSession(ctx, first, badNonce); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("unrelated query is not proof: %v", err)
	}
	w, err := f.db.GetWorker(ctx, "a")
	if err != nil || w.ObservedStatus != "ready" {
		t.Fatalf("ambiguous old response quarantined Worker: %+v, %v", w, err)
	}
	first.QueryNonce = "fresh-for-retired"
	if err := f.db.CheckWorkerSampleSession(ctx, first, q(first, 80*time.Millisecond, 100*time.Millisecond)); !errors.Is(err, registry.ErrWorkerIdentityConflict) {
		t.Fatalf("fresh authenticated old response did not quarantine: %v", err)
	}
	w, err = f.db.GetWorker(ctx, "a")
	if err != nil || w.ObservedStatus != "identity_conflict" {
		t.Fatalf("Worker identity isolation was not durable: %+v, %v", w, err)
	}
	next.QueryNonce = "new-answer"
	next.Sequence = 2
	if err := f.db.RecordWorkerSample(ctx, next, q(next, 110*time.Millisecond, 120*time.Millisecond)); !errors.Is(err, registry.ErrWorkerIdentityConflict) {
		t.Fatalf("sampling silently lifted identity isolation: %v", err)
	}
	if err := f.db.CheckWorkerEntrance(ctx, "a", "start"); !errors.Is(err, registry.ErrWorkerIdentityConflict) {
		t.Fatalf("identity conflict did not gate new action: %v", err)
	}
}

func TestStoppedCreateClearsZeroHoldAndStartRequiresPinnedWritableStorage(t *testing.T) {
	f := placementDB(t)
	ctx := context.Background()
	a := f.worker(t, "a")
	a.Profiles[0].Artifacts = []string{"example@sha256:test"}
	a.Budget.Allocated.MemoryMiB = a.Budget.Capacity.MemoryMiB
	a.Budget.Capacity.StorageBytes = 4 << 30
	if err := f.db.RecordArtifactPlacement(ctx, "a", "global-a", "bundle", "example@sha256:test", "root", 1<<30); err != nil {
		t.Fatal(err)
	}
	savePlacementSample(t, f.db, a)
	req := f.request("offline")
	req.DesiredPower = "stopped"
	req.Request = []byte(`{"start":false,"resources":{"cpu_count":2,"memory_mib":6144}}`)
	req.Placement.Resources = placement.Resources{}
	req.Placement.Headroom = placement.Resources{}
	req.Placement.ArtifactDigest = "example@sha256:test"
	op, _, err := f.db.Accept(ctx, req)
	if err != nil || op.WorkerID != "a" {
		t.Fatalf("stopped create requires no resource hold: %+v, %v", op, err)
	}
	if _, err := f.db.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Dispatching, Stage: "preflight", Dispatch: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Observing, Stage: "verify"}); err != nil {
		t.Fatal(err)
	}
	var epoch int64
	observation := registry.Observation{ObservedState: "stopped", NativeState: "stopped", Availability: "blocked",
		ExpectedExecutionEpoch: &epoch, Native: &registry.NativeObservation{
			Execution: rt.ExecutionRef{InstanceID: "source"}, PowerState: registry.PowerStopped, VerifiedLaunch: true}}
	done := registry.TransitionRequest{State: registry.Succeeded, Stage: "completed", Effect: registry.EffectApplied, Observation: &observation,
		PromoteBinding: true, DesiredPower: "stopped"}
	if _, err := f.db.Transition(ctx, op.ID, done); err != nil {
		t.Fatal(err)
	}
	held, err := f.db.GetPlacementReservation(ctx, op.ID)
	if err != nil || held.Phase != placement.Released || held.Resources != (placement.Resources{}) {
		t.Fatalf("stopped create reservation = %+v, %v", held, err)
	}
	start := registry.AcceptRequest{PrincipalID: f.actor, PrincipalScope: req.PrincipalScope, Epoch: f.epoch,
		Key: "start", Scope: "POST /v1/machines/" + op.MachineID + "/start", Kind: "start", MachineID: op.MachineID,
		Heavy: true, ExpectedGeneration: 1, Request: []byte(`{}`), AdmitRuntime: req.AdmitRuntime}
	if _, _, err := f.db.Accept(ctx, start); !errors.Is(err, placement.ErrNoCandidate) {
		t.Fatalf("independent start accepted with no memory: %v", err)
	}
	for _, volume := range []struct {
		id, mode string
		capacity int64
	}{{"write", "rw", 2 << 30}, {"read", "ro", 7 << 30}} {
		attachmentID := "attach-" + volume.id
		raw, err := json.Marshal(rt.VolumeObservation{ID: volume.id, CapacityBytes: volume.capacity,
			Attachments: []rt.VolumeAttachment{{ID: attachmentID, Mode: volume.mode}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.DB().ExecContext(ctx, `INSERT INTO volumes
			(id,owner_id,name,runtime_instance_id,runtime_bundle_id,revision,state,worker_receipt_json,created_at)
			VALUES(?,?,?,'global-a','bundle',1,'available',?,0)`, volume.id, f.actor, volume.id, string(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.DB().ExecContext(ctx, `INSERT INTO volume_attachments
			(id,volume_id,machine_id,binding_id,state,revision) VALUES(?,?,?,?,'reserved',1)`, attachmentID, volume.id, op.MachineID, op.BindingID); err != nil {
			t.Fatal(err)
		}
	}
	a.Sequence, a.QueryNonce = 2, "compute-free"
	a.Budget.Allocated.MemoryMiB = 0
	savePlacementSample(t, f.db, a)
	started, _, err := f.db.Accept(ctx, start)
	if err != nil || started.WorkerID != "a" {
		t.Fatalf("start after budget released = %+v, %v", started, err)
	}
	held, err = f.db.GetPlacementReservation(ctx, started.ID)
	if err != nil || held.Resources.StorageBytes != 3<<30 || held.Resources.MemoryMiB != 6144 {
		t.Fatalf("start charged resources %+v, %v", held, err)
	}
}

func TestPlacementUsesEachRuntimeExactStorageCapacity(t *testing.T) {
	f := placementDB(t)
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		report := f.worker(t, id)
		report.Budget.Capacity.StorageBytes = 2 << 30
		savePlacementSample(t, f.db, report)
	}
	req := f.request("per-route-disk")
	req.Placement.StorageByRuntimeID = map[string]int64{"global-a": 1 << 30, "global-b": 3 << 30}
	op, _, err := f.db.Accept(ctx, req)
	if err != nil || op.WorkerID != "a" {
		t.Fatalf("exact per-route capacity placement = %+v, %v", op, err)
	}
	reserve, err := f.db.GetPlacementReservation(ctx, op.ID)
	if err != nil || reserve.Resources.StorageBytes != 1<<30 {
		t.Fatalf("stored selected route capacity = %+v, %v", reserve, err)
	}
}

func TestColdPlacementCannotSpendWarmStock(t *testing.T) {
	ctx := t.Context()
	fixture := placementDB(t)
	sample := fixture.worker(t, "warm-owner")
	sample.Budget.Allocated = sample.Budget.Capacity
	sample.Budget.Allocated.HeavySlots = 0
	savePlacementSample(t, fixture.db, sample)
	route := rt.BundleRoute{WorkerID: "warm-owner", InstanceID: "global-warm-owner", LocalInstanceID: "serve", BundleID: "bundle"}
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,child_fork)
		VALUES('dfwarm-000000000000000000000000',?,'{}','private-incarnation',
			'{"ready":{"operation_id":"private-child","observation":{"execution":{"instance_id":"warm-private","incarnation_id":"private-incarnation","execution_epoch":1}}}}')`,
		string(encodedRoute)); err != nil {
		t.Fatal(err)
	}
	request := fixture.request("warm-owner-full")
	request.Placement.Mode, request.Placement.WorkerID = placement.Pinned, route.WorkerID
	if _, _, err := fixture.db.Accept(ctx, request); !errors.Is(err, placement.ErrNoCandidate) {
		t.Fatalf("saturated placement passed before a warm claim could transfer stock: %v", err)
	}
	var available string
	if err := fixture.db.ReadDB().QueryRowContext(ctx, `SELECT ready_incarnation FROM warm_pool_slots`).Scan(&available); err != nil || available != "private-incarnation" {
		t.Fatalf("rejected placement consumed the already charged warm stock: %q %v", available, err)
	}
}
