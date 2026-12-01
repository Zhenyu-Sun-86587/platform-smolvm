package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"sandbox-platform/internal/execbridge"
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
