package runtime

import (
	"context"
	"time"
)

const BucketStorageOperation = "bucket_storage"

// BucketStorage is optional and requires an online block backend on this
// Worker. AttemptID is stable across dispatch and lost-reply reconciliation.
type BucketStorage interface {
	BucketStatus(context.Context, ExecutionRef) (BucketStorageStatus, error)
	BucketConfigure(context.Context, BucketStorageRequest) (BucketStorageStatus, error)
}

type BucketStorageRequest struct {
	Expected   ExecutionRef `json:"expected"`
	InstanceID string       `json:"instance_id"`
	Backend    string       `json:"backend,omitempty"`
	AttemptID  string       `json:"attempt_id"`
	Sync       bool         `json:"sync,omitempty"`
}

type BucketStorageStatus struct {
	Backend          string           `json:"backend"`
	Status           string           `json:"status"`
	AttemptID        string           `json:"attempt_id,omitempty"`
	ClosureDigest    string           `json:"closure_digest,omitempty"`
	Durability       string           `json:"durability"`
	LastRemoteCommit *time.Time       `json:"last_remote_commit,omitempty"`
	RemoteRef        *BucketRemoteRef `json:"remote_ref,omitempty"`
	Unsynced         bool             `json:"unsynced"`
}

// BucketRemoteRef identifies the exact verified immutable closure that can be
// imported if the Worker and its local writer are lost.
type BucketRemoteRef struct {
	ClosureDigest   string   `json:"closure_digest"`
	BundleDigest    string   `json:"bundle_digest"`
	ReaderID        string   `json:"reader_id"`
	DiskGenerations []string `json:"disk_generations"`
}
