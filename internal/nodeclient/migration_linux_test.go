package nodeclient

import (
	"slices"
	"testing"

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/storage"
)

func TestMigrationRootsUseCurrentNodeOffer(t *testing.T) {
	current := nodeproto.NodeIdentity{JournalID: "journal", NodeSession: "current"}
	offer := &nodeproto.MigrationReuseOffer{Node: current, Roots: []string{"other", "base", "base", "../untrusted"}}
	manifest := storage.Manifest{Members: map[string]storage.Member{
		"blocks/base/data":         {},
		"blocks/../untrusted/data": {},
		"statepoints/example/meta": {},
	}}
	if got := migrationRoots(current, offer, manifest); !slices.Equal(got, []string{"base"}) {
		t.Fatalf("reuse roots = %v", got)
	}
	if got := migrationRoots(nodeproto.NodeIdentity{JournalID: "journal", NodeSession: "previous"}, offer, manifest); len(got) != 0 {
		t.Fatalf("previous Node session enabled omission: %v", got)
	}
	if got := migrationRoots(current, nil, manifest); len(got) != 0 {
		t.Fatalf("older Node enabled omission: %v", got)
	}
}

func TestMigrationPrecopyChunksRequireSessionAndDigestMatch(t *testing.T) {
	current := nodeproto.NodeIdentity{JournalID: "journal", NodeSession: "current"}
	h1 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	h2 := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	d1 := "sha256:" + h1
	d2 := "sha256:" + h2
	offer := &nodeproto.MigrationReuseOffer{
		Node: current,
		PrecopyChunks: map[string]string{
			h1: d1,
			h2: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		},
	}
	manifest := storage.Manifest{Members: map[string]storage.Member{
		"statepoints/cap-1/objects/" + h1: {Bytes: 1234, Digest: d1},
		"statepoints/cap-1/objects/" + h2: {Bytes: 5678, Digest: d2},
		"statepoints/cap-1/meta.json":     {Bytes: 64, Digest: d1},
		"blocks/base/data":                {Bytes: 4096, Digest: d1},
	}}
	got, saved := migrationPrecopyChunks(current, offer, manifest)
	if !slices.Equal(got, []string{h1}) || saved != 1234 {
		t.Fatalf("reused precopy = %v saved=%d, want [%s] 1234", got, saved, h1)
	}
	if got, _ := migrationPrecopyChunks(nodeproto.NodeIdentity{JournalID: "journal", NodeSession: "old"}, offer, manifest); len(got) != 0 {
		t.Fatalf("stale node session reused precopy: %v", got)
	}
	if got, _ := migrationPrecopyChunks(current, nil, manifest); len(got) != 0 {
		t.Fatalf("nil offer reused precopy: %v", got)
	}
}
