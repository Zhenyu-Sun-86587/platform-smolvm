package tasks

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestJournalReadResumesAtOffsetAndOnExit(t *testing.T) {
	binding := Binding{MachineID: "machine", Namespace: "ns", Generation: 1, Nonce: "nonce"}
	m := &manager{j: journal{t.TempDir()}, boot: "boot", binding: &binding}
	if err := m.setBinding(binding); err != nil {
		t.Fatal(err)
	}
	index := taskIndex{ID: "task", RunID: "run"}
	for _, p := range []string{m.j.run("run", "stdout"), m.j.run("run", "stderr")} {
		if err := mkdir(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJSON(m.j.index("ns", "task"), index); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(m.j.run("run", "request.json"), taskRequest{RunID: "run", BootID: "boot"}); err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context, r Request) <-chan Response {
		done := make(chan Response, 1)
		r.Binding = &binding
		r.TaskID = "task"
		go func() {
			m.mu.Lock()
			out, err := m.handle(ctx, r)
			m.mu.Unlock()
			if err != nil {
				out.Error = &RPCError{Message: err.Error()}
			}
			done <- out
		}()
		return done
	}
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	status := read(ctx, Request{Method: "status", AfterState: "accepted"})
	output := read(ctx, Request{Method: "output", Wait: true})
	var indexOut LogIndex
	var err error
	if indexOut.CommittedTo, err = m.j.transfer("run", "stdout", 0, []byte("first"), true); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(m.j.run("run", "stdout", "index.json"), indexOut); err != nil {
		t.Fatal(err)
	}
	select {
	case page := <-output:
		if page.Output == nil || string(page.Output.Data) != "first" || page.Output.Next != 5 {
			t.Fatalf("output: %+v", page)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	tail := read(ctx, Request{Method: "output", Offset: 5, Wait: true})
	if err := writeJSON(m.j.run("run", "result.json"), result{State: "succeeded", Stdout: indexOut}); err != nil {
		t.Fatal(err)
	}
	if p := <-status; p.Task == nil || p.Task.State != "succeeded" {
		t.Fatal(p)
	}
	if p := <-tail; p.Output == nil || p.Output.Next != 5 || !p.Output.Complete || len(p.Output.Data) != 0 {
		t.Fatal(p)
	}
}

func TestIdleJournalWaitIsCancellable(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	dir := t.TempDir()
	calls := 0
	err := waitJournal(ctx, time.Minute, nil, []string{dir}, func() (bool, error) {
		calls++
		if calls == 2 {
			stop()
		}
		return false, nil
	})
	if !errors.Is(err, os.ErrClosed) && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
