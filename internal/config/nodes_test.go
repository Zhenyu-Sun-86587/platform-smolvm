package config

import (
	"strings"
	"testing"

	"sandbox-platform/internal/nodeproto"
)

func TestNodeAcceptsPackagedStateReaderIDs(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	node := Node{ID: "worker-a", Endpoint: "https://127.0.0.1:9443", Generation: 1,
		Pin: digest, CA: "/tmp/ca.pem", Certificate: "/tmp/client.pem", Key: "/tmp/key.pem",
		Routes: []NodeRoute{{
			Route:    nodeproto.Route{RuntimeInstanceID: "worker-a-runtime", LocalInstanceID: "deep", BundleDigest: digest},
			Manifest: "/tmp/bundle.json",
		}}}
	for _, candidate := range []struct {
		reader string
		valid  bool
	}{
		{"reader", true},
		{"managed-acceptance:" + digest, true},
		{"candidate:" + strings.Repeat("b", 40) + ":" + strings.Repeat("c", 40), true},
		{"", false},
		{"reader\n", false},
		{"reader with spaces", false},
	} {
		node.Routes[0].Reader = candidate.reader
		if err := validateNodes([]Node{node}, map[string]bool{}); (err == nil) != candidate.valid {
			t.Errorf("reader %q, want valid=%t, got %v", candidate.reader, candidate.valid, err)
		}
	}
}
