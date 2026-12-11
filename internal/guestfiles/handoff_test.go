package guestfiles

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"

	"sandbox-platform/internal/handoff"
	rt "sandbox-platform/internal/runtime"
)

func writeFramedJSON(t *testing.T, w io.Writer, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
	if _, err := w.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
}

func readFramedJSON(t *testing.T, r io.Reader, dst any) {
	t.Helper()
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(buf, dst); err != nil {
		t.Fatal(err)
	}
}

func TestHandoffUnsupportedReturnsExplicitCapabilityError(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	go func() {
		var req request
		readFramedJSON(t, serverConn, &req)
		writeFramedJSON(t, serverConn, map[string]any{
			"status":       "pong",
			"version":      1,
			"capabilities": []string{Capability, CapabilityV2}, // no handoff capability
		})
	}()
	s, err := open(context.Background(), clientConn, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	_, err = s.HandoffScan([]byte("/home/pock/workspace/app"), true, false, nil)
	var capErr *rt.CapabilityError
	if !errors.As(err, &capErr) || capErr.Status.ReasonCode != "GUEST_HANDOFF_SYNC_UNSUPPORTED" {
		t.Fatalf("expected GUEST_HANDOFF_SYNC_UNSUPPORTED, got %v", err)
	}
}

func TestHandoffScanRoundTrip(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	expected := handoff.TreeSnapshot{
		Root:   "/home/pock/workspace/demo",
		Exists: true,
		Entries: []handoff.TreeEntry{
			{Path: "README.md", Kind: "file", Mode: 0o644, Size: 5, SHA256: "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"},
		},
	}
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_ = json.NewEncoder(gz).Encode(expected)
	_ = gz.Close()
	payload := gzBuf.Bytes()
	digest := sha256.Sum256(payload)

	go func() {
		var req request
		readFramedJSON(t, serverConn, &req)
		writeFramedJSON(t, serverConn, map[string]any{
			"status":       "pong",
			"version":      1,
			"capabilities": []string{Capability, CapabilityV2, handoff.Capability},
		})
		var scanReq request
		readFramedJSON(t, serverConn, &scanReq)
		writeFramedJSON(t, serverConn, map[string]any{
			"status": "data_chunk",
			"data":   payload,
			"done":   false,
		})
		writeFramedJSON(t, serverConn, map[string]any{
			"status": "ok",
			"data": map[string]any{
				"bytes":  len(payload),
				"sha256": hex.EncodeToString(digest[:]),
			},
		})
	}()

	s, err := open(context.Background(), clientConn, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	snap, err := s.HandoffScan([]byte("/home/pock/workspace/demo"), true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Root != expected.Root || len(snap.Entries) != 1 || snap.Entries[0].Path != "README.md" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}
