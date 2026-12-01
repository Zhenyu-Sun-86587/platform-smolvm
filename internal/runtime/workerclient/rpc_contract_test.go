//go:build linux

package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rt "sandbox-platform/internal/runtime"
)

func TestSeqpacketRPCEnvelopeCancelAndSecurityContract(t *testing.T) {
	// 1. Non-root peer socket must be refused by SO_PEERCRED gate when running unprivileged.
	if os.Geteuid() != 0 {
		sock := filepath.Join(t.TempDir(), "nonroot-worker.sock")
		ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: sock, Net: "unixpacket"})
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			if conn, err := ln.AcceptUnix(); err == nil {
				defer conn.Close()
				time.Sleep(50 * time.Millisecond)
			}
		}()
		c := Client{Socket: sock, Bundle: "sha256:test-bundle"}
		_, err = callJSON[map[string]any](c, context.Background(), request{
			Method:      "QueryOperation",
			OperationID: "op-nonroot",
		})
		if err == nil || !strings.Contains(err.Error(), "privileged local peer") {
			t.Fatalf("non-root peer err = %v, want privileged local peer refusal", err)
		}
	}

	// 2. Scope validation refuses missing execution on scoped methods before dialing.
	_, err := callJSON[map[string]any](Client{Socket: "/tmp/nonexistent.sock", Bundle: "sha256:test-bundle"}, context.Background(), request{
		Method: "SubmitNativeResize",
	})
	if err == nil || !strings.Contains(err.Error(), "invalid local Worker execution scope") {
		t.Fatalf("unscoped call err = %v, want invalid scope error", err)
	}

	// 3. readReply over real SOCK_SEQPACKET: valid envelope, structured Fault, mismatched request_id, and prompt deadline unblock.
	startPeer := func(send func(*net.UnixConn)) (*net.UnixConn, func()) {
		t.Helper()
		sock := filepath.Join(t.TempDir(), "reply.sock")
		ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: sock, Net: "unixpacket"})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			conn, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			defer conn.Close()
			send(conn)
		}()
		cli, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: sock, Net: "unixpacket"})
		if err != nil {
			_ = ln.Close()
			t.Fatal(err)
		}
		return cli, func() { _ = cli.Close(); _ = ln.Close() }
	}

	// 3a. Valid JSON result envelope.
	cli, cleanup := startPeer(func(c *net.UnixConn) {
		b, _ := json.Marshal(map[string]any{
			"protocol":   protocol,
			"request_id": "QueryOperation",
			"result":     map[string]any{"ok": true},
		})
		_, _ = c.Write(b)
	})
	raw, _ := cli.SyscallConn()
	body, _, err := readReply(raw, "QueryOperation", nil)
	cleanup()
	if err != nil || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("readReply valid = %q, err=%v", string(body), err)
	}

	// 3b. Structured Fault maps E_RESOURCE_PRESSURE to rt.ErrResourcePressure.
	cli, cleanup = startPeer(func(c *net.UnixConn) {
		b, _ := json.Marshal(map[string]any{
			"protocol":   protocol,
			"request_id": "QueryOperation",
			"error":      map[string]any{"code": "E_RESOURCE_PRESSURE", "message": "memory full"},
		})
		_, _ = c.Write(b)
	})
	raw, _ = cli.SyscallConn()
	_, _, err = readReply(raw, "QueryOperation", nil)
	cleanup()
	var fault *Fault
	if !errors.As(err, &fault) || fault.Code != "E_RESOURCE_PRESSURE" || !errors.Is(err, rt.ErrResourcePressure) {
		t.Fatalf("readReply fault = %v, want E_RESOURCE_PRESSURE / rt.ErrResourcePressure", err)
	}

	// 3c. Mismatched request_id is rejected.
	cli, cleanup = startPeer(func(c *net.UnixConn) {
		b, _ := json.Marshal(map[string]any{
			"protocol":   protocol,
			"request_id": "OtherMethod",
			"result":     map[string]any{},
		})
		_, _ = c.Write(b)
	})
	raw, _ = cli.SyscallConn()
	_, _, err = readReply(raw, "QueryOperation", nil)
	cleanup()
	if err == nil {
		t.Fatal("readReply accepted mismatched request_id")
	}

	// 3d. Deadline/cancellation unblocks readReply promptly without hanging.
	hold := make(chan struct{})
	defer close(hold)
	cli, cleanup = startPeer(func(_ *net.UnixConn) { <-hold })
	_ = cli.SetDeadline(time.Now().Add(100 * time.Millisecond))
	raw, _ = cli.SyscallConn()
	t0 := time.Now()
	_, _, err = readReply(raw, "WaitOperationChange", nil)
	cleanup()
	if err == nil || time.Since(t0) > 2*time.Second {
		t.Fatalf("readReply deadline err=%v elapsed=%v", err, time.Since(t0))
	}
}
