package nodegateway

import (
	"context"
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
