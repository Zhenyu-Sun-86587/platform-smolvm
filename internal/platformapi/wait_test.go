package platformapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestWaitReauthenticatesAfterCommittedChange(t *testing.T) {
	s, db, _, token := newTestAPIServer(t)
	reads := 0
	s.waitRoutes("test-wait", "key", "ready", func(r *http.Request, p auth.Principal, _ string, _ int64) (any, bool, error) {
		reads++
		if reads != 1 {
			t.Fatal("revoked principal was allowed to continue the wait")
		}
		if _, err := db.DB().ExecContext(r.Context(), "UPDATE credentials SET revoked_at=? WHERE id=?", time.Now().UnixMilli(), p.CredentialID); err != nil {
			t.Fatal(err)
		}
		appendTestEvent(t, db, "maintenance", "", "", map[string]bool{"test": true})
		return nil, false, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/test-wait/events/wait", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized || reads != 1 {
		t.Fatalf("revoked wait: %d %s (%d reads)", w.Code, w.Body, reads)
	}
}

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
	v.Ready, v.execReady, v.sshReady = false, false, false
	v.Binding.GuestManagementEvidence = lifecycle.JSON(map[string]any{
		"ssh_ready": true, "ssh_execution": old,
		"exec_stream": rt.GuestExecStreamEvidence{Execution: b.ExecutionRef(), Supported: true},
	})
	v.projectReadiness()
	if v.Ready || !v.execReady || v.sshReady {
		t.Fatalf("current Exec evidence should satisfy only the Exec condition: %+v", v)
	}
	v.Binding.Generation--
	v.Ready, v.execReady, v.sshReady = false, false, false
	v.projectReadiness()
	if ready, err := machineReady(v, "ready", "", 0); err != nil || ready {
		t.Fatalf("old binding ready: %v, %v", ready, err)
	}
}
