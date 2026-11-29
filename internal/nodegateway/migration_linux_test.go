package nodegateway

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"testing"

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/storage"
)

func TestMigrationStreamRejectsUnknownOrUndeclaredRoots(t *testing.T) {
	manifest := storage.Manifest{Members: map[string]storage.Member{
		storage.WorkerManifestFile: {},
		"blocks/base/data":         {},
	}}
	tests := []struct {
		name  string
		roots []string
		code  string
	}{
		{"old stream", nil, ""},
		{"not in manifest", []string{"different"}, nodeproto.CodeInvalid},
		{"unregistered", []string{"base"}, nodeproto.CodeMigrationRootUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, code := migrationStreamManifest(context.Background(), Route{}, manifest, test.roots)
			if code != test.code || len(manifest.Members) != 2 {
				t.Fatalf("stream fault = %q, original manifest = %+v", code, manifest)
			}
			if code == "" && len(stream.Members) != 2 {
				t.Fatalf("compatible stream omitted bytes: %+v", stream)
			}
		})
	}
}

func TestMigrationStreamHeaderOmitsPrecopyBytesAndValidatesHashes(t *testing.T) {
	h1 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	h2 := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	d1 := "sha256:" + h1
	d2 := "sha256:" + h2
	m1 := "statepoints/cap-1/objects/" + h1
	m2 := "statepoints/cap-1/objects/" + h2
	manifest := storage.Manifest{Members: map[string]storage.Member{
		storage.WorkerManifestFile: {Bytes: 100, Digest: d1},
		m1:                         {Bytes: 4000, Digest: d1},
		m2:                         {Bytes: 2500, Digest: d2},
	}}
	header, total := migrationStreamHeader(manifest, map[string]string{m1: h1})
	if header == nil || total != 2600 {
		t.Fatalf("total wire bytes = %d, want 2600 (100 + 2500)", total)
	}
	n := binary.BigEndian.Uint32(header[:4])
	var members []struct {
		Name        string `json:"name"`
		Bytes       int64  `json:"bytes"`
		Digest      string `json:"digest"`
		PrecopyHash string `json:"precopy_hash"`
	}
	if err := json.Unmarshal(header[4:4+n], &members); err != nil {
		t.Fatalf("unmarshal header: %v", err)
	}
	var sawPrecopy, sawWire bool
	for _, m := range members {
		if m.Name == m1 {
			if m.PrecopyHash != h1 {
				t.Fatalf("precopied member missing precopy_hash: %+v", m)
			}
			sawPrecopy = true
		}
		if m.Name == m2 {
			if m.PrecopyHash != "" {
				t.Fatalf("wire member unexpectedly marked precopy: %+v", m)
			}
			sawWire = true
		}
	}
	if !sawPrecopy || !sawWire {
		t.Fatalf("missing expected members: %+v", members)
	}
	if _, code := migrationStreamPrecopy(context.Background(), Route{}, "mig-1", manifest, []string{"not-a-hash"}); code != nodeproto.CodeInvalid {
		t.Fatalf("bad hash code = %q, want %q", code, nodeproto.CodeInvalid)
	}
	if _, code := migrationStreamPrecopy(context.Background(), Route{}, "mig-1", manifest, []string{h2, h1}); code != nodeproto.CodeInvalid {
		t.Fatalf("unsorted hash code = %q, want %q", code, nodeproto.CodeInvalid)
	}
}
