package volumes_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/volumes"
)

func TestCreateVolumePlacementAndExclusiveClaim(t *testing.T) {
	ctx := t.Context()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner, err := auth.New(db).Bootstrap(ctx, "owner", "volume-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	organization, err := db.CurrentOrganization(ctx, owner.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	route := rt.BundleRoute{InstanceID: "fixture-serve", BundleID: "fixture-bundle"}
	if err := db.RegisterRuntime(ctx, route, "fixture.sock", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "fixture-system", Name: "System", Version: 1, ImageDigest: "sha256:fixture"}); err != nil {
		t.Fatal(err)
	}
	const volume = "vol_fixture"
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO volumes VALUES(?,?,?, ?,?,1,'available','{"lifecycle":"persistent"}',1)`,
		volume, owner.ID, "Data", route.InstanceID, route.BundleID); err != nil {
		t.Fatal(err)
	}
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	items := []rt.CreateVolumeAttachment{{VolumeID: volume, MountPath: "/data", Mode: "ro"}}
	selected, worker, err := volumes.CreateRoute(ctx, db.ReadDB(), owner.ID, items)
	if err != nil || selected.RuntimeInstanceID != route.InstanceID || worker != rt.LocalWorkerID {
		t.Fatalf("placement for the volume = %+v, %s, %v", selected, worker, err)
	}
	accept := func(name string) (registry.Operation, error) {
		op, _, err := db.Accept(ctx, registry.AcceptRequest{
			Kind: "create", Name: name, TemplateID: "fixture-system", Key: name, Scope: "POST /v1/machines",
			Epoch: ctl.ControlEpoch, PrincipalID: owner.ID, DesiredPower: "stopped",
			OrganizationID: organization.ID, IdempotencyOrganizationID: organization.ID,
			Request:          json.RawMessage(`{"boot_mode":"system","volume_attachments":[{"volume_id":"vol_fixture","mount_path":"/data","mode":"ro"}]}`),
			UseCreateRuntime: true,
			ResolveCreateDefaults: func(context.Context, *sql.Tx) (json.RawMessage, json.RawMessage, error) {
				return json.RawMessage(`{"boot_mode":"system","runtime_instance_id":"fixture-serve"}`), nil, nil
			},
			AdmitRuntime: func(got rt.BundleRoute, _ string) error {
				if got.Key() != route.Key() {
					return registry.ErrConflict
				}
				return nil
			},
			OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
				return volumes.ClaimForCreate(ctx, db, tx, op, items)
			},
		})
		return op, err
	}
	type result struct {
		op  registry.Operation
		err error
	}
	results := make(chan result, 2)
	for _, name := range []string{"candidate-a", "candidate-b"} {
		go func() { op, err := accept(name); results <- result{op, err} }()
	}
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	var active *registry.ActiveOperationError
	if first.err != nil || !errors.As(second.err, &active) || active.OperationID != first.op.ID {
		t.Fatalf("exclusive create result = %s (%v), %s (%v)", first.op.ID, first.err, second.op.ID, second.err)
	}
	if first.op.RuntimeInstanceID != route.InstanceID || first.op.WorkerID != rt.LocalWorkerID {
		t.Fatalf("unexpected Worker selection: %+v", first.op.BundleRoute())
	}
	ownership, err := db.MachineOwnership(ctx, first.op.MachineID)
	if err != nil || first.op.OrganizationID != organization.ID || ownership.OrganizationID != organization.ID ||
		ownership.OwnerPrincipalID != owner.ID || ownership.Visibility != registry.MachinePrivate {
		t.Fatalf("volume-backed create ownership = %+v, operation organization = %q, err = %v",
			ownership, first.op.OrganizationID, err)
	}
	replay, err := accept(first.op.MachineName)
	if err != nil || replay.ID != first.op.ID {
		t.Fatalf("replay changed the original claim: %q %v", replay.ID, err)
	}
	if _, err := db.Cancel(ctx, first.op.ID); err != nil {
		t.Fatal(err)
	}
	if next, err := accept("candidate-c"); err != nil || next.ID == first.op.ID {
		t.Fatalf("cancelled creation still holds the volume: %q %v", next.ID, err)
	}
}

func TestCheckMountOverlapAndCopyMountPath(t *testing.T) {
	ctx := t.Context()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner, err := auth.New(db).Bootstrap(ctx, "owner", "volume-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	organization, err := db.CurrentOrganization(ctx, owner.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	route := rt.VolumeRoute{RuntimeInstanceID: "fixture-serve", RuntimeBundleID: "fixture-bundle"}
	if err := db.RegisterRuntime(ctx, rt.BundleRoute{InstanceID: route.RuntimeInstanceID, BundleID: route.RuntimeBundleID}, "fixture.sock", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "fixture-system", Name: "System", Version: 1, ImageDigest: "sha256:fixture"}); err != nil {
		t.Fatal(err)
	}
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	createMachine := func(name string) (string, string) {
		op, _, err := db.Accept(ctx, registry.AcceptRequest{
			Kind: "create", Name: name, TemplateID: "fixture-system", Key: name, Scope: "POST /v1/machines",
			Epoch: ctl.ControlEpoch, PrincipalID: owner.ID, DesiredPower: "stopped",
			OrganizationID: organization.ID, IdempotencyOrganizationID: organization.ID,
			Request:          json.RawMessage(`{"boot_mode":"system","runtime_instance_id":"fixture-serve"}`),
			UseCreateRuntime: true,
			ResolveCreateDefaults: func(context.Context, *sql.Tx) (json.RawMessage, json.RawMessage, error) {
				return json.RawMessage(`{"boot_mode":"system","runtime_instance_id":"fixture-serve"}`), nil, nil
			},
			AdmitRuntime: func(rt.BundleRoute, string) error { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		return op.MachineID, op.BindingID
	}
	parentMachine, parentBinding := createMachine("parent-vm")
	childMachine, childBinding := createMachine("child-vm")

	parentObs := rt.VolumeObservation{
		ID: "vol_parent", OwnerID: owner.ID, Lifecycle: "persistent", Revision: 2, State: "available",
		Attachments: []rt.VolumeAttachment{{ID: "vatt_parent", InstanceID: "inst_p", DeviceKey: "hotplug-rw-0", Mode: "rw", State: "reserved", Revision: 1}},
	}
	childObs := rt.VolumeObservation{
		ID: "vol_child", OwnerID: owner.ID, Lifecycle: "persistent", Revision: 1, State: "available",
		Attachments: []rt.VolumeAttachment{{ID: "vatt_child", InstanceID: "inst_c", DeviceKey: "hotplug-rw-0", Mode: "rw", State: "reserved", Revision: 1}},
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := volumes.Apply(ctx, tx, route, "Parent", parentMachine, parentBinding, "vatt_parent", "attach", parentObs); err != nil {
		t.Fatal(err)
	}
	if err := volumes.SetMountPath(ctx, tx, "vatt_parent", "/home/pock/data"); err != nil {
		t.Fatal(err)
	}
	if err := volumes.CheckMountOverlapTx(ctx, tx, owner.ID, parentMachine, "/home/pock/data/sub"); !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("expected conflict on overlapping mount, got %v", err)
	}
	if err := volumes.CheckMountOverlapTx(ctx, tx, owner.ID, parentMachine, "/home/pock/data2"); err != nil {
		t.Fatalf("unexpected conflict on disjoint mount: %v", err)
	}
	if err := volumes.Apply(ctx, tx, route, "Child", childMachine, childBinding, "vatt_child", "attach", childObs); err != nil {
		t.Fatal(err)
	}
	if err := volumes.CopyMountPath(ctx, tx, parentBinding, "vatt_child", childObs); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mounts, err := volumes.BindingMounts(ctx, db.ReadDB(), childBinding)
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 1 || mounts[0].AttachmentID != "vatt_child" || mounts[0].Path != "/home/pock/data" {
		t.Fatalf("child mounts = %+v, want vatt_child -> /home/pock/data", mounts)
	}
}
