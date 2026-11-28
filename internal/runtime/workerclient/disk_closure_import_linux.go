package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

type DiskClosureImport struct {
	ID                   string          `json:"import_id"`
	ClosureDigest        string          `json:"closure_digest"`
	WorkerManifestDigest string          `json:"worker_manifest_digest"`
	ReaderID             string          `json:"state_reader_id"`
	GenerationIDs        []string        `json:"generation_ids"`
	BundleManifest       json.RawMessage `json:"bundle_manifest"`
}

type DiskClosureReceipt struct {
	ID            string   `json:"import_id"`
	ClosureDigest string   `json:"closure_digest"`
	GenerationIDs []string `json:"generation_ids"`
	Phase         string   `json:"phase"`
}

// ImportImmutableClosure enrolls immutable disk generations using a verified
// private staging directory. Activation and writable heads are separate.
func (c Client) ImportImmutableClosure(ctx context.Context, input DiskClosureImport, directory *os.File) (DiskClosureReceipt, error) {
	if directory == nil {
		return DiskClosureReceipt{}, errors.New("disk closure import requires a readable directory descriptor")
	}
	info, statErr := directory.Stat()
	flags, flagsErr := unix.FcntlInt(directory.Fd(), unix.F_GETFL, 0)
	if statErr != nil || flagsErr != nil || !info.IsDir() || flags&(unix.O_ACCMODE|unix.O_PATH) != unix.O_RDONLY {
		return DiskClosureReceipt{}, errors.New("disk closure import requires a readable directory descriptor")
	}
	result, _, err := c.call(ctx, request{Method: "ImportImmutableClosure", Payload: input,
		Descriptors: []descriptor{{ResourceID: input.ID, Role: "closure_directory"}}}, directory, nil)
	if err != nil {
		return DiskClosureReceipt{}, err
	}
	var receipt DiskClosureReceipt
	if err := json.Unmarshal(result, &receipt); err != nil || receipt.ID != input.ID || receipt.ClosureDigest != input.ClosureDigest ||
		receipt.Phase != "imported" || !slices.Equal(receipt.GenerationIDs, input.GenerationIDs) {
		return DiskClosureReceipt{}, workerReplyError("ImportImmutableClosure", errors.New("Worker disk closure receipt differs from the requested scope"))
	}
	return receipt, nil
}

// ReleaseImmutableClosure drops the import pin or cancels unpublished staging.
// Call it after the target has acquired its own durable references.
func (c Client) ReleaseImmutableClosure(ctx context.Context, id, closureDigest, workerManifestDigest string) error {
	result, _, err := c.call(ctx, request{Method: "ReleaseImmutableClosure", Payload: map[string]string{
		"import_id": id, "closure_digest": closureDigest, "worker_manifest_digest": workerManifestDigest,
	}}, nil, nil)
	if err != nil {
		return err
	}
	var receipt DiskClosureReceipt
	if err := json.Unmarshal(result, &receipt); err != nil || receipt.ID != id || receipt.ClosureDigest != closureDigest || receipt.Phase != "released" {
		return workerReplyError("ReleaseImmutableClosure", errors.New("Worker disk closure release receipt differs from the requested scope"))
	}
	return nil
}
