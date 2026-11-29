package nodeclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"slices"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/storage"
)

func (m MigrationControl) CanPrewarmMigration(root string) bool {
	return slices.Contains(m.Source.routeInfo().MigrationPrewarmRoots, root) &&
		slices.Contains(m.Target.routeInfo().MigrationPrewarmRoots, root)
}

type templateSource struct {
	member  string
	body    io.ReadCloser
	closure []byte
}

func (s templateSource) OpenMember(_ context.Context, name string) (io.ReadCloser, error) {
	switch name {
	case storage.WorkerManifestFile:
		return io.NopCloser(bytes.NewReader(s.closure)), nil
	case s.member:
		return s.body, nil
	default:
		return nil, storage.ErrMissing
	}
}

func (m MigrationControl) prewarm(ctx context.Context, wire nodeproto.MigrationStep) (rt.MigrationReceipt, error) {
	in := wire.Request
	root, ok := nodeproto.InspectedTemplateRoot(in.Ticket, in.Hold)
	if !ok {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	closure, err := templateClosure(in.Ticket, root)
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(closure))
	member := nodeproto.MigrationRootMember(root.ID)
	manifest, err := storage.NewManifest(in.Ticket.Source.BundleDigest, in.Ticket.Source.ReaderID, []string{root.ID}, map[string]storage.Member{
		storage.WorkerManifestFile: {Digest: digest, Bytes: int64(len(closure))},
		member:                     {Digest: root.Digest, Bytes: root.Bytes},
	})
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	inspect := migrationWire(rt.MigrationStepRequest{
		Ticket: in.Ticket, Step: rt.MigrationInspectSource, Hold: in.Hold,
	})
	body, count, _, err := backupStream(ctx, m.Source, nodeproto.MigrationTemplateRootPath, inspect)
	if err != nil {
		return rt.MigrationReceipt{}, fmt.Errorf("open source migration template: %w", err)
	}
	defer body.Close()
	if count != root.Bytes {
		return rt.MigrationReceipt{}, fmt.Errorf("%w: source migration template size", rt.ErrConflict)
	}
	source := templateSource{member: member, body: body, closure: closure}
	return m.Target.receiveMigration(ctx, wire, migrationArchive{manifest, digest, source}, nil)
}

// Build an immutable native closure with the one block proven by inspection.
func templateClosure(ticket rt.MigrationTicket, root nodeproto.MigrationTemplateRoot) ([]byte, error) {
	type block struct {
		ID     string  `json:"resource_id"`
		Bytes  int64   `json:"capacity_bytes"`
		Volume *string `json:"volume_id"`
		Parent *string `json:"backing_id"`
		Digest string  `json:"content_sha256"`
		Sealed bool    `json:"sealed,omitempty"`
	}
	return json.Marshal(struct {
		Schema      string            `json:"schema"`
		ID          string            `json:"backup_id"`
		Bundle      string            `json:"bundle_digest"`
		Reader      string            `json:"state_reader_id"`
		Captures    []struct{}        `json:"captures"`
		Generations []string          `json:"generations"`
		Blocks      map[string]block  `json:"blocks"`
		Digests     map[string]string `json:"block_digests"`
		Members     map[string]int64  `json:"members"`
	}{
		Schema: "NativeBackupClosure/1", ID: nodeproto.MigrationWarmImportID(ticket),
		Bundle: ticket.Source.BundleDigest, Reader: ticket.Source.ReaderID, Captures: []struct{}{},
		Generations: []string{root.ID},
		Blocks:      map[string]block{root.ID: {ID: root.ID, Bytes: root.Bytes, Digest: root.Digest, Sealed: root.Sealed}},
		Digests:     map[string]string{root.ID: root.Digest},
		Members:     map[string]int64{nodeproto.MigrationRootMember(root.ID): root.Bytes},
	})
}
