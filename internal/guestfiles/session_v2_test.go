package guestfiles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func fakeAgentV2(t *testing.T, authorize func(context.Context) error, serve func(net.Conn)) *Session {
	t.Helper()
	host, guest := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer guest.Close()
		expectRequest(t, guest, "ping")
		replyFrame(t, guest, response{Status: "pong", Version: 1, Capabilities: []string{Capability, CapabilityV2}})
		serve(guest)
	}()
	t.Cleanup(func() {
		_ = host.Close()
		<-done
	})
	session, err := open(t.Context(), host, authorize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestSystemFileV2RequiresAdvertisedCapability(t *testing.T) {
	session, err := fakeAgent(t, t.Context(), allow, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	capabilities, err := session.CapabilitiesV2()
	if err != nil || capabilities.Version != 1 || capabilities.MaxUploadBytes != MaxUpload {
		t.Fatalf("v1 capabilities = %+v, %v", capabilities, err)
	}
	_, err = session.StatV2([]byte("/workspace/data"), false)
	var fault *rt.CapabilityError
	if !errors.As(err, &fault) || fault.Status.Status != "unsupported" {
		t.Fatalf("v2 stat on v1 = %v", err)
	}
}

func TestSystemFileV2PreservesPathFailure(t *testing.T) {
	for _, tc := range []struct {
		guestCode, fileCode string
		cause               error
	}{
		{"NOT_FOUND", "FILE_NOT_FOUND", rt.ErrNotFound},
		{"FILE_PERMISSION_DENIED", "FILE_PERMISSION_DENIED", auth.ErrForbidden},
		{"FILE_NOT_DIRECTORY", "FILE_NOT_DIRECTORY", nil},
	} {
		t.Run(tc.guestCode, func(t *testing.T) {
			session := fakeAgentV2(t, allow, func(conn net.Conn) {
				expectRequest(t, conn, "system_files_v2")
				replyFrame(t, conn, response{Status: "error", Code: tc.guestCode, Message: "guest path failure"})
			})
			_, err := session.StatV2([]byte("/workspace/data"), false)
			if PathFailureCode(err) != tc.fileCode || tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("stat returned %v (file code %q)", err, PathFailureCode(err))
			}
		})
	}
}

func TestSystemFileV2DesktopDropDoesNotFallBackToRootWrite(t *testing.T) {
	session := fakeAgentV2(t, allow, func(conn net.Conn) {
		var unexpected [1]byte
		if _, err := conn.Read(unexpected[:]); !errors.Is(err, io.EOF) {
			t.Errorf("unadvertised desktop upload sent a request: %v", err)
		}
	})
	sum := sha256.Sum256(nil)
	_, err := session.WriteV2(V2Write{
		Path: []byte("/home/sandbox-desktop/file"), SHA256: hex.EncodeToString(sum[:]),
		Overwrite: "reject", DesktopOwner: true,
	}, bytes.NewReader(nil), nil)
	var capability *rt.CapabilityError
	if !errors.As(err, &capability) || capability.Capability != CapabilityDesktopDrop {
		t.Fatalf("desktop drop on an older agent = %v", err)
	}
}

func TestSystemFileV2ZeroByteWriteVerifiesReceipt(t *testing.T) {
	sum := sha256.Sum256(nil)
	digest := hex.EncodeToString(sum[:])
	path := []byte("/tmp/raw-\xff")
	session := fakeAgentV2(t, allow, func(conn net.Conn) {
		begin := expectRequest(t, conn, "system_files_v2").V2
		if begin == nil || begin.Operation != "write_begin" || !bytes.Equal(begin.Path, path) || begin.Size != 0 || begin.SHA256 != digest {
			t.Errorf("invalid v2 write begin %+v", begin)
		}
		replyFrame(t, conn, map[string]any{"status": "ok"})
		commit := expectRequest(t, conn, "system_files_v2").V2
		if commit == nil || commit.Operation != "write_commit" {
			t.Errorf("invalid v2 commit %+v", commit)
		}
		replyFrame(t, conn, map[string]any{"status": "ok", "data": map[string]any{
			"bytes": 0, "sha256": digest, "path": "/tmp/raw-\uFFFD", "path_bytes": path,
		}})
	})
	receipt, err := session.WriteV2(V2Write{Path: path, Size: 0, SHA256: digest, Overwrite: "reject"}, bytes.NewReader(nil), nil)
	if err != nil || receipt.Bytes != 0 || receipt.SHA256 != digest || !bytes.Equal(receipt.PathBytes, path) {
		t.Fatalf("zero-byte receipt = %+v, %v", receipt, err)
	}
}

func TestSystemFileV2ExecutionFenceInterruptsStalledUpload(t *testing.T) {
	started := make(chan struct{})
	var stale atomic.Bool
	session := fakeAgentV2(t, func(context.Context) error {
		if stale.Load() {
			return registry.ErrGeneration
		}
		return nil
	}, func(conn net.Conn) {
		expectRequest(t, conn, "system_files_v2")
		replyFrame(t, conn, map[string]any{"status": "ok"})
		close(started)
		var unexpected [1]byte
		if _, err := conn.Read(unexpected[:]); !errors.Is(err, io.EOF) {
			t.Errorf("stale upload sent more bytes: %v", err)
		}
	})
	reader, writer := io.Pipe()
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		digest := sha256.Sum256([]byte{1})
		_, err := session.WriteV2(V2Write{
			Path: []byte("/tmp/data"), Size: 1, SHA256: hex.EncodeToString(digest[:]), Overwrite: "replace",
		}, reader, nil)
		done <- err
	}()
	<-started
	stale.Store(true)
	select {
	case err := <-done:
		if !errors.Is(err, registry.ErrGeneration) {
			t.Fatalf("stale v2 upload = %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("execution replacement did not interrupt the request reader")
	}
}
