package platformapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type bucketStatusTestWorker struct {
	m12TestAdapter
	status rt.BucketStorageStatus
	err    error
	calls  []rt.BucketStorageRequest
}

func (worker *bucketStatusTestWorker) BucketStatus(context.Context, rt.ExecutionRef) (rt.BucketStorageStatus, error) {
	return worker.status, worker.err
}

func (worker *bucketStatusTestWorker) BucketConfigure(_ context.Context, request rt.BucketStorageRequest) (rt.BucketStorageStatus, error) {
	worker.calls = append(worker.calls, request)
	if len(worker.calls) == 1 {
		return rt.BucketStorageStatus{Backend: "bucket", Status: "pending", AttemptID: request.AttemptID,
			Durability: "local_fsync", Unsynced: true}, nil
	}
	report := worker.status
	report.Status, report.AttemptID, report.Durability, report.Unsynced = "ready", request.AttemptID, "remote_committed", false
	return report, nil
}

func TestBucketPendingKeepsVerifiedRemoteCommit(t *testing.T) {
	initial := time.Now().UTC().Add(-time.Minute)
	worker := &bucketStatusTestWorker{status: rt.BucketStorageStatus{
		Backend: "bucket", Status: "unsynced", Durability: "local_fsync", Unsynced: true,
		LastRemoteCommit: &initial, ClosureDigest: m12TestDigest,
		RemoteRef: &rt.BucketRemoteRef{ClosureDigest: m12TestDigest, BundleDigest: m12TestDigest,
			ReaderID: "reader", DiskGenerations: []string{"root-before", "data-before"}},
	}}
	f := newM12StorageFixture(t, worker)
	ctx := t.Context()
	if _, err := f.DB.DB().ExecContext(ctx, "UPDATE runtime_bindings SET power_state='running' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	path := "/v1/machines/" + m12TestMachine + "/storage"
	body := `{"sync":true,"expected_generation":1}`
	revision := f.storageMachine().Revision
	var sync registry.Operation
	f.request(http.MethodPut, path, body, "sync", f.manageToken, revision, http.StatusAccepted, &sync)
	if err := f.driveBucketStorage(ctx, f.storageJob(sync.ID)); err != nil {
		t.Fatal(err)
	}
	pending := f.storageJob(sync.ID).Op
	var state rt.BucketStorageStatus
	if err := json.Unmarshal(pending.Result, &state); err != nil || pending.State != registry.Observing ||
		pending.Effect != registry.EffectUnknown || state.AttemptID != sync.ID || !state.Unsynced ||
		state.Durability != "local_fsync" || state.RemoteRef == nil || state.ClosureDigest != m12TestDigest {
		t.Fatalf("pending sync discarded verified commit or reported success: %+v %+v (%v)", pending, state, err)
	}

	worker.err = rt.ErrUnavailable
	state = rt.BucketStorageStatus{}
	f.request(http.MethodGet, path, "", "", f.readToken, 0, http.StatusOK, &state)
	if state.Status != "unavailable" || state.Durability != "unknown" || !state.Unsynced ||
		state.LastRemoteCommit == nil || !state.LastRemoteCommit.Equal(initial) || state.AttemptID != sync.ID {
		t.Fatalf("unavailable Worker hid the last verified commit: %+v", state)
	}
	var replay registry.Operation
	f.request(http.MethodPut, path, body, "sync", f.manageToken, revision, http.StatusAccepted, &replay)
	if replay.ID != sync.ID {
		t.Fatalf("replaying original PUT dispatched a new operation: %+v", replay)
	}

	next := initial.Add(time.Second)
	digest := "sha256:" + strings.Repeat("a", 64)
	worker.status.LastRemoteCommit, worker.status.ClosureDigest = &next, digest
	worker.status.RemoteRef = &rt.BucketRemoteRef{ClosureDigest: digest, BundleDigest: m12TestDigest,
		ReaderID: "reader", DiskGenerations: []string{"root-after", "data-after"}}
	if err := f.driveBucketStorage(ctx, f.storageJob(sync.ID)); err != nil {
		t.Fatal(err)
	}
	newest := f.storageJob(sync.ID).Op
	state = rt.BucketStorageStatus{}
	if err := json.Unmarshal(newest.Result, &state); err != nil || newest.State != registry.Succeeded ||
		newest.Effect != registry.EffectApplied || state.Durability != "remote_committed" ||
		state.ClosureDigest != digest || state.Unsynced || len(worker.calls) != 2 || worker.calls[0] != worker.calls[1] {
		t.Fatalf("original sync did not finish with the new receipt: %+v %+v (%v)", newest, state, err)
	}
}
