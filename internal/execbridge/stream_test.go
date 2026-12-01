package execbridge

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	rt "sandbox-platform/internal/runtime"
)

func TestStreamRunStreamsBytesPropagatesExitAndCancelsCleanly(t *testing.T) {
	// 1. Streaming stdout/stderr chunks + exit code wakes blocked readers cleanly.
	s := New(0, "running")
	var step atomic.Int32
	exitCode := 42
	doneCh := make(chan Snapshot, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	go func() {
		snap := s.Run(ctx, func(ctx context.Context, req rt.ExecRead) (rt.ExecSession, error) {
			switch step.Add(1) {
			case 1:
				return rt.ExecSession{
					State:  "running",
					Output: []rt.OutputChunk{{Stream: "stdout", Offset: 0, Data: []byte("hello ")}},
					Next:   6,
					End:    6,
				}, nil
			default:
				return rt.ExecSession{
					State:    "exited",
					Done:     true,
					ExitCode: &exitCode,
					Output:   []rt.OutputChunk{{Stream: "stderr", Offset: 6, Data: []byte("world\n")}},
					Next:     12,
					End:      12,
				}, nil
			}
		})
		doneCh <- snap
	}()

	var got []byte
	var cursor uint64
	for {
		snap, changed := s.Read(cursor, 64)
		for _, ch := range snap.Output {
			got = append(got, ch.Data...)
		}
		cursor = snap.Next
		if snap.Done {
			if snap.ExitCode == nil || *snap.ExitCode != 42 {
				t.Fatalf("exit code = %v, want 42", snap.ExitCode)
			}
			break
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatal("timed out waiting for exec stream update")
		}
	}
	if string(got) != "hello world\n" {
		t.Fatalf("streamed bytes = %q, want %q", string(got), "hello world\\n")
	}
	select {
	case finalSnap := <-doneCh:
		if !finalSnap.Done || finalSnap.State != "exited" {
			t.Fatalf("unexpected final snapshot: %+v", finalSnap)
		}
	case <-ctx.Done():
		t.Fatal("observed callback did not fire on exit")
	}

	// 2. Context cancellation during a blocked Reader must settle promptly.
	s2 := New(0, "running")
	lostCh := make(chan Snapshot, 1)
	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() {
		snap := s2.Run(ctx2, func(ctx context.Context, _ rt.ExecRead) (rt.ExecSession, error) {
			<-ctx.Done()
			return rt.ExecSession{}, ctx.Err()
		})
		lostCh <- snap
	}()
	cancel2()
	select {
	case snap := <-lostCh:
		if !snap.Done || snap.State != "session_lost" {
			t.Fatalf("canceled stream snapshot = %+v, want session_lost", snap)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled Stream.Run hung instead of exiting promptly")
	}
}

func TestGuestHandshakeTransfersSocketAndClosesCancelledStartup(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	if err := guestHandshake(ctx, conn, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	cancel()
	// The startup context no longer owns the admitted command's socket.
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = conn.Write([]byte("a")) }()
	var b [1]byte
	if _, err := io.ReadFull(peer, b[:]); err != nil || b[0] != 'a' {
		t.Fatalf("admitted stream %q, %v", b, err)
	}

	pending, other := net.Pipe()
	defer pending.Close()
	defer other.Close()
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	entered, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- guestHandshake(ctx, pending, func() error {
			close(entered)
			_, err := io.ReadFull(pending, b[:])
			return err
		})
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled startup kept its socket")
		}
	case <-time.After(time.Second):
		t.Fatal("startup blocked after cancellation")
	}
}
