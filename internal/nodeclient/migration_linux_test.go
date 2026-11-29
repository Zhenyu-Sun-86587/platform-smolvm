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
