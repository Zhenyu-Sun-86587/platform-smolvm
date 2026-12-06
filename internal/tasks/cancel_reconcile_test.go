package tasks

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCancelReconcileRetriesAfterInitialKillError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cgRoot := t.TempDir()
	binding := Binding{MachineID: "machine", Namespace: "ns", Generation: 1, Nonce: "nonce"}
	m := &manager{
		j:          journal{root},
		root:       cgRoot,
		boot:       "boot",
		retention:  time.Hour,
		binding:    &binding,
		cancelWake: make(chan struct{}, 1),
	}
	if err := m.setBinding(binding); err != nil {
		t.Fatal(err)
	}
	const runID = "run_retry"
	for _, p := range []string{m.j.run(runID, "stdout"), m.j.run(runID, "stderr")} {
		if err := mkdir(p); err != nil {
			t.Fatal(err)
		}
	}
	cgPath, err := makeCgroup(cgRoot, runID)
	if err != nil {
		t.Fatal(err)
	}
	ino, dev, err := cgroupIdentity(cgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgPath, "cgroup.events"), []byte("populated 1\nfrozen 0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(m.j.index("ns", "task_retry"), taskIndex{ID: "task_retry", RunID: runID}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(m.j.run(runID, "request.json"), taskRequest{RunID: runID, BootID: "boot"}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(m.j.run(runID, "runner.json"), Identity{
		BootID: "boot",
		Cgroup: cgPath,
		Inode:  ino,
		Device: dev,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(context.Background())
	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		m.reconcile(ctx)
	}()
	defer func() {
		stop()
		<-reconcileDone
	}()

	// Wait briefly so reconcile settles into the idle state with cancelCh == nil.
	time.Sleep(25 * time.Millisecond)

	// cgroup.kill is absent so the synchronous kill attempt fails, while cancel.json is persisted.
	grace := 0
	index := taskIndex{ID: "task_retry", RunID: runID}
	m.mu.Lock()
	task, inspectErr := m.inspect(binding, index)
	if inspectErr != nil {
		m.mu.Unlock()
		t.Fatal(inspectErr)
	}
	_, cancelErr := m.cancel(Request{TaskID: "task_retry", OperationID: "op_cancel_1", GraceSeconds: &grace}, index, task)
	m.mu.Unlock()
	if cancelErr == nil {
		t.Fatal("expected initial cancel kill attempt to fail when cgroup.kill is absent")
	}

	// Now make cgroup.kill writable and verify the background reconciler automatically
	// retries and writes "1" without any second API call.
	killFile := filepath.Join(cgPath, "cgroup.kill")
	if err := os.WriteFile(killFile, nil, 0644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(killFile)
		if err == nil && string(data) == "1" {
			// Clear killFile while populated stays 1 to confirm reconciliation keeps driving until empty.
			if err := os.WriteFile(killFile, nil, 0644); err != nil {
				t.Fatal(err)
			}
			deadline2 := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline2) {
				again, err := os.ReadFile(killFile)
				if err == nil && string(again) == "1" {
					if err := os.WriteFile(filepath.Join(cgPath, "cgroup.events"), []byte("populated 0\nfrozen 0\n"), 0644); err != nil {
						t.Fatal(err)
					}
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatal("reconciler stopped driving kill while cgroup remained populated")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("reconciler did not retry persisted cancellation after initial kill error")
}
