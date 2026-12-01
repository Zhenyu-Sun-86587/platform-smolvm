package nodegateway

import (
	"maps"
	"slices"
	"testing"

	"sandbox-platform/internal/storage"
)

func TestMigrationRootsUseCurrentNodeOffer(t *testing.T) {

	roots := []string{"other", "base", "base", "../untrusted"}
	manifest := storage.Manifest{Members: map[string]storage.Member{
		"blocks/base/data":         {},
		"blocks/../untrusted/data": {},
		"statepoints/example/meta": {},
	}}
	for _, offered := range [][]string{roots, nil} {
		members := migrationMembers("test", offered, nil, manifest)
		want := maps.Clone(manifest.Members)
		if len(offered) > 0 {
			delete(want, "blocks/base/data")
		}
		for _, m := range members {
			if _, ok := want[m.Name]; !ok {
				t.Fatal(m.Name)
			}
			delete(want, m.Name)
		}
		if len(want) > 0 {
			t.Fatal("missing members", want)
		}
	}
}

func TestMigrationOnlyOmitsChunksRecordedInHeldCut(t *testing.T) {

	h1 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	h2 := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	d1 := "sha256:" + h1
	d2 := "sha256:" + h2
	manifest := storage.Manifest{Members: map[string]storage.Member{
		"statepoints/cap-1/objects/" + h1: {Bytes: 1234, Digest: d1},
		"statepoints/cap-1/objects/" + h2: {Bytes: 5678, Digest: d2},
		"statepoints/cap-1/meta.json":     {Bytes: 64, Digest: d1},
		"blocks/base/data":                {Bytes: 4096, Digest: d1},
	}}
	for _, c := range []struct{ precopied, want []string }{
		{[]string{h1}, []string{h1}}, {[]string{"nonmember"}, nil}, {nil, nil},
	} {
		var reused []string
		for _, m := range migrationMembers("test", nil, c.precopied, manifest) {
			if m.PrecopyHash != "" {
				reused = append(reused, m.PrecopyHash)
				if m.Bytes != 1234 {
					t.Fatal("incorrect reused length", m)
				}
			}
		}
		if !slices.Equal(reused, c.want) {
			t.Fatalf("reused %v, want %v", reused, c.want)
		}
	}
}
