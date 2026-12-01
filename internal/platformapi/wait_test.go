package platformapi

import (
	"context"
	"testing"
	"time"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestCommittedWaitKeysAndRollback(t *testing.T) {
	_, db, _, _ := newTestAPIServer(t)
	ctx := t.Context()
	first, release := db.Watch("events")
	defer release()
	other, releaseOther := db.Watch("op_unrelated")
	defer releaseOther()
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.AppendEvent(ctx, tx, "maintenance", "", "", map[string]bool{"test": true}, true); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first:
		t.Fatal("rolled-back event notified")
	default:
	}
	empty, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Commit(ctx, empty); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first:
		t.Fatal("empty commit published the rolled-back event")
	default:
	}
	appendTestEvent(t, db, "maintenance", "", "", map[string]bool{"test": true})
	select {
	case <-first:
	default:
		t.Fatal("durable event did not wake its readers")
	}
	select {
	case <-other:
		t.Fatal("unrelated operation woke")
	default:
	}

	ctx, cancel := context.WithCancel(ctx)
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- db.Until(ctx, "op_cancel", func() (bool, error) { close(entered); return false, nil }) }()
	<-entered
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled wait retained its reader")
	}
}

func TestMachineWaitUsesPublishedExecution(t *testing.T) {
	b := &registry.Binding{Status: "current", Generation: 2, ExecutionEpoch: 9, IncarnationID: "inc", RuntimeInstanceObjectID: "instance", RuntimeBundleID: "bundle"}
	v := machineView{Machine: registry.Machine{BindingGeneration: 2}, Binding: b, GuestStatus: "ready", PowerState: registry.PowerRunning}
	old := b.ExecutionRef()
	old.ExecutionEpoch--
	for _, ref := range []rt.ExecutionRef{old, b.ExecutionRef()} {
		v.Binding.GuestManagementEvidence = lifecycle.JSON(map[string]any{"ssh_ready": true, "ssh_execution": ref, "exec_stream": rt.GuestExecStreamEvidence{Execution: ref, Supported: true}})
		v.projectReadiness()
		if v.Ready != (ref == b.ExecutionRef()) {
			t.Fatalf("JSON readiness for epoch %d: %v", ref.ExecutionEpoch, v.Ready)
		}
		for _, predicate := range []string{"ready", "exec", "ssh"} {
			ready, err := machineReady(v, predicate, "", 0)
			if err != nil || ready != (ref == b.ExecutionRef()) {
				t.Fatalf("predicate %s on epoch %d: %v %v", predicate, ref.ExecutionEpoch, ready, err)
			}
		}
	}
	v.Binding.Generation--
	v.Ready, v.execReady, v.sshReady = false, false, false
	v.projectReadiness()
	if ready, err := machineReady(v, "ready", "", 0); err != nil || ready {
		t.Fatalf("old binding ready: %v, %v", ready, err)
	}
}
