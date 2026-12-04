package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/execbridge"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestExecWaitSharesSnapshotAndResumesAtByteCursor(t *testing.T) {
	s := &Server{}
	x := execRecord{ID: "exec_test", Machine: "m", Binding: "b", Current: "b"}
	stream := execbridge.New(0, "running")
	s.execStreams.Store(x.ID, stream)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	type page struct {
		execResponse
		err error
	}
	read := func(path string) <-chan page {
		result := make(chan page, 1)
		go func() {
			r := httptest.NewRequestWithContext(ctx, "GET", "/v1/execs/exec_test"+path, nil)
			w := httptest.NewRecorder()
			var got page
			got.err = s.getExec(w, r, x)
			if got.err == nil {
				got.err = json.Unmarshal(w.Body.Bytes(), &got.execResponse)
			}
			result <- got
		}()
		return result
	}
	snap := <-read("/output")
	if snap.err != nil || snap.Done || snap.Next != 0 {
		t.Fatal(snap)
	}
	status := read("?after_state=running")
	first := read("/output?wait=true&cursor=0&limit=2")
	stream.Observe(rt.ExecSession{State: "running", Output: []rt.OutputChunk{{Stream: "stdout", Data: []byte("abc")}}})
	if got := <-first; got.err != nil || got.Next != 2 || string(got.Output[0].Data) != "ab" {
		t.Fatal(got)
	}
	if got := <-read("/output?wait=true&cursor=2"); got.err != nil || got.Next != 3 || string(got.Output[0].Data) != "c" {
		t.Fatal(got)
	}
	tail := read("/output?wait=true&cursor=3")
	stream.Observe(rt.ExecSession{State: "exited", Done: true, End: 3, Next: 3})
	for _, ch := range []<-chan page{tail, status} {
		if got := <-ch; got.err != nil || !got.Done || got.State != "exited" {
			t.Fatal(got)
		}
	}
	s.execStreams.Store(x.ID, execbridge.New(0, "running"))
	pending := read("/output?wait=true")
	cancel()
	if got := <-pending; !errors.Is(got.err, context.Canceled) {
		t.Fatal(got)
	}
}

func TestExecFollowerReleasesAfterTerminalObservation(t *testing.T) {
	s, _, _, _ := newTestAPIServer(t)
	for _, lost := range []bool{false, true} {
		stream := execbridge.New(0, "running")
		released := 0
		s.followExec(execRecord{ID: "exec_observer"}, stream, func() {
			released++
			if view, _ := stream.Read(0, 0); !view.Done {
				t.Fatalf("released active stream: %+v", view)
			}
		}, func() {
			if lost {
				stream.Lost("disconnected")
			} else {
				stream.Observe(rt.ExecSession{State: "exited", Done: true})
			}
		})
		if released != 1 {
			t.Fatalf("release count %d", released)
		}
	}
}

func TestOfflineTaskStatusUsesCommittedReceiptAndGuestReplyCheck(t *testing.T) {
	s, db, _, token := newTestAPIServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t_wait", Name: "wait", Version: 1, ImageDigest: "sha256:" + strings.Repeat("b", 64)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('m_111111111111','task-wait','t_wait',1,1,'stopped','{}','{}',0);
		INSERT INTO tasks(id,machine_id,binding_generation,task_namespace,guest_task_id,start_token,spec_hash,spec_json,state,result_json,environment_revision)
		VALUES ('task_wait','m_111111111111',1,'ns','guest','token','hash','{}','running','{"state":"running"}','{"revision":7}')`); err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "m_111111111111")
	r := httptest.NewRequestWithContext(ctx, "GET", "/v1/tasks/task_wait?after_state=running", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); s.mux.ServeHTTP(w, r) }()
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state='succeeded',result_json='{"state":"succeeded"}' WHERE id='task_wait'`); err != nil {
		t.Fatal(err)
	}
	if err := registry.AppendEvent(ctx, tx, "task", "m_111111111111", "", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(ctx, tx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"succeeded"`) || !strings.Contains(w.Body.String(), `"revision":7`) {
		t.Fatalf("receipt %d %s", w.Code, w.Body.String())
	}

	target, err := s.taskTarget(ctx, "task_wait")
	if err != nil {
		t.Fatal(err)
	}
	denied := errors.New("grant revoked")
	guest := httptest.NewRecorder()
	err = s.readMachineTask(guest, r, target, "status", nil, func(context.Context) error { return denied })
	if !errors.Is(err, denied) || guest.Body.Len() != 0 {
		t.Fatalf("revoked read returned %v and %q", err, guest.Body.String())
	}
}
