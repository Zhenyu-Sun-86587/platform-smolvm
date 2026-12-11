package platformapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"testing"

	"sandbox-platform/internal/handoff"
	"sandbox-platform/internal/registry"
)

func TestResolveWorkspacePath(t *testing.T) {
	cases := []struct {
		home, in, want string
	}{
		{"/home/pock", "~", "/home/pock"},
		{"/home/pock", "~/workspace/app", "/home/pock/workspace/app"},
		{"/home/pock", "workspace/app", "/home/pock/workspace/app"},
		{"/home/pock", "/tmp/demo", "/tmp/demo"},
	}
	for _, tc := range cases {
		if got := resolveWorkspacePath(tc.home, tc.in); got != tc.want {
			t.Fatalf("resolveWorkspacePath(%q, %q) = %q, want %q", tc.home, tc.in, got, tc.want)
		}
	}
}

func TestRegistryMachineHandoffBaselineRoundTrip(t *testing.T) {
	ctx := context.Background()
	store, err := registry.Open(ctx, t.TempDir()+"/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	snap := handoff.TreeSnapshot{
		Root:   "/home/pock/workspace/demo",
		Exists: true,
		Entries: []handoff.TreeEntry{
			{Path: "main.go", Kind: "file", Mode: 0o644, Size: 12, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
	}
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if err := json.NewEncoder(gz).Encode(snap); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	rec, err := store.RecordMachineHandoff(ctx, registry.MachineHandoff{
		MachineID:     "m_test1",
		Direction:     "handoff",
		RemotePath:    "/home/pock/workspace/demo",
		LocalName:     "demo",
		StreamSHA256:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		FileCount:     1,
		TransferBytes: 64,
		CreatedBy:     "owner",
	})
	if err != nil || rec.ID == "" {
		t.Fatalf("RecordMachineHandoff: %+v %v", rec, err)
	}
	if err := store.UpdateMachineHandoffBaseline(ctx, "m_test1", "/home/pock/workspace/demo", gzBuf.Bytes(), 1); err != nil {
		t.Fatal(err)
	}
	raw, ok, err := store.LatestMachineHandoffBaseline(ctx, "m_test1", "/home/pock/workspace/demo")
	if err != nil || !ok {
		t.Fatalf("LatestMachineHandoffBaseline: ok=%v err=%v", ok, err)
	}
	got, err := gunzipSnapshot(raw)
	if err != nil || len(got.Entries) != 1 || got.Entries[0].Path != "main.go" {
		t.Fatalf("gunzipSnapshot: %+v %v", got, err)
	}
	items, err := store.ListMachineHandoffs(ctx, "m_test1", 10)
	if err != nil || len(items) != 1 || items[0].ID != rec.ID {
		t.Fatalf("ListMachineHandoffs: %+v %v", items, err)
	}
}
