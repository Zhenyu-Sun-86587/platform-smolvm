package platformapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/maintenance"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/internal/storage"
)

type archiveFixtureRuntime struct{ rt.Adapter }

func (archiveFixtureRuntime) Health(context.Context) (rt.Health, error) {
	return rt.Health{}, nil
}

func (archiveFixtureRuntime) Ready(context.Context) error { return nil }

// Exercise the authenticated API, original operation, persisted residency and
// configured S3 transport against a scoped object endpoint.
func TestSnapshotArchiveRoundTripThroughOperation(t *testing.T) {
	const checkpoint = "a captured standalone checkpoint"
	checkpointKey := fmt.Sprintf("/fixture/archive-test/closure/v1/objects/sha256/%x", sha256.Sum256([]byte(checkpoint)))
	var mu sync.Mutex
	objects := make(map[string][]byte)
	type readGate struct{ started, resume chan struct{} }
	var checkpointGate *readGate
	objectsAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/fixture/archive-test/closure/v1/") ||
			!strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=fixture-access/") {
			t.Errorf("invalid S3 request scope or signature scheme: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		if r.Method == http.MethodGet && r.URL.Path == checkpointKey && checkpointGate != nil {
			gate := checkpointGate
			checkpointGate = nil
			mu.Unlock()
			close(gate.started)
			select {
			case <-gate.resume:
			case <-r.Context().Done():
				return
			}
			mu.Lock()
		}
		defer mu.Unlock()
		object, exists := objects[r.URL.Path]
		switch r.Method {
		case http.MethodGet:
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(object)))
			_, _ = w.Write(object)
		case http.MethodPut:
			if r.Header.Get("If-None-Match") != "*" {
				t.Error("S3 write can replace an immutable object")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if exists {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			payload, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil || int64(len(payload)) != r.ContentLength ||
				r.Header.Get("X-Amz-Content-Sha256") != fmt.Sprintf("%x", sha256.Sum256(payload)) {
				t.Errorf("invalid S3 request payload: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			objects[r.URL.Path] = payload
			w.Header().Set("ETag", `"opaque-etag"`)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected object API method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(objectsAPI.Close)
	pauseNextCheckpointRead := func() (<-chan struct{}, func()) {
		gate := &readGate{started: make(chan struct{}), resume: make(chan struct{})}
		mu.Lock()
		checkpointGate = gate
		mu.Unlock()
		resume := sync.OnceFunc(func() { close(gate.resume) })
		t.Cleanup(resume)
		return gate.started, resume
	}
	t.Setenv("M12_FIXTURE_ACCESS", "fixture-access")
	t.Setenv("M12_FIXTURE_SECRET", "fixture-secret")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	cfg.Database.Path = filepath.Join(cfg.StateDir, "registry.db")
	cfg.Storage.KeyFile = filepath.Join(cfg.StateDir, "snapshot.key")
	cfg.Storage.Silo = &storage.S3Config{
		Endpoint: objectsAPI.URL, Region: "us-east-1", Bucket: "fixture", Prefix: "archive-test",
		AddressStyle: "path", Version: "controlled", AccessKeyIDEnv: "M12_FIXTURE_ACCESS",
		SecretAccessKeyEnv: "M12_FIXTURE_SECRET", StageDir: cfg.StateDir,
	}
	db, err := registry.Open(ctx, cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	installSnapshotStorageTestSchema(t, ctx, db)
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "fixture", Name: "Fixture", Version: 1, ImageDigest: "fixture-image"}); err != nil {
		t.Fatal(err)
	}
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := snapshots.Open(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	catalog.ArchiveProvider, err = cfg.SiloArchiveProvider()
	if err != nil {
		t.Fatal(err)
	}
	const id, source = "snap_archive_fixture", "m_fixture"
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO machines
		(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES (?,?,'fixture',1,0,'stopped','{}','{}',0)`, source, source); err != nil {
		t.Fatal(err)
	}
	dir, err := catalog.Reserve(ctx, id, source, "clone", "test", 1)
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := snapshots.Capture(dir, strings.NewReader(checkpoint), 1024, snapshots.Manifest{
		SourceMachineID: source, SourceGeneration: 1, OperationID: "op_fixture", TemplateID: "fixture",
		TemplateDigest: "fixture-image", Purpose: "clone", TaskContent: "clean", GuestStatus: "ready",
		CaptureReceipt: json.RawMessage(`{"ready":true}`),
	}, catalog.KeyID, catalog.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err = catalog.Publish(ctx, id, artifact, true); err != nil {
		t.Fatal(err)
	}
	server := New(lifecycle.New(db, rt.NewResolver(archiveFixtureRuntime{}, nil), cfg), catalog, nil)
	owner, err := server.Auth.Bootstrap(ctx, "owner", "bounded-test-password")
	if err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, source)
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, token, err := server.Auth.IssueTokenTx(ctx, tx, owner, "archive-fixture", auth.Scope{Access: auth.AccessManage}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, key string, revision int64, want int, out any, input ...string) {
		t.Helper()
		body := "{}"
		if len(input) != 0 {
			body = input[0]
		}
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		r.Host = server.ManagementHost()
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		if revision != 0 {
			r.Header.Set("If-Match", fmt.Sprintf(`"%d"`, revision))
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatalf("decode %s %s: %v", method, path, err)
			}
		}
	}
	getSnapshot := func(want string) int64 {
		t.Helper()
		var item struct {
			Revision  int64  `json:"revision"`
			Residency string `json:"residency"`
		}
		call(http.MethodGet, "/v1/snapshots/"+id, "", 0, http.StatusOK, &item)
		if item.Residency != want || item.Revision < 1 {
			t.Fatalf("Snapshot residency = %+v, want %s", item, want)
		}
		return item.Revision
	}
	settle := func(id, want string) registry.Operation {
		t.Helper()
		timer := time.NewTicker(10 * time.Millisecond)
		defer timer.Stop()
		for {
			var op registry.Operation
			call(http.MethodGet, "/v1/operations/"+id, "", 0, http.StatusOK, &op)
			if op.Terminal() || op.State == registry.RecoveryRequired {
				if op.State != want {
					t.Fatalf("operation %s state = %s, want %s: %s", id, op.State, want, op.Error)
				}
				return op
			}
			select {
			case <-timer.C:
			case <-ctx.Done():
				t.Fatalf("operation %s did not settle: %s", id, op.State)
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	archiveRevision := getSnapshot("local")
	var archive registry.Operation
	call(http.MethodPost, "/v1/snapshots/"+id+"/archive", "archive-fixture", archiveRevision, http.StatusAccepted, &archive)
	settle(archive.ID, registry.Succeeded)
	remoteRevision := getSnapshot("remote")
	localPath := filepath.Join(catalog.Root, id, snapshots.CheckpointFile)
	if _, err = os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("remote commit did not release the unpinned local file: %v", err)
	}
	var replay registry.Operation
	call(http.MethodPost, "/v1/snapshots/"+id+"/archive", "archive-fixture", archiveRevision, http.StatusAccepted, &replay)
	if replay.ID != archive.ID {
		t.Fatalf("archive replay returned %q, want %q", replay.ID, archive.ID)
	}
	readStarted, resume := pauseNextCheckpointRead()
	var waiting struct {
		Error struct {
			SnapshotID  string `json:"snapshot_id"`
			OperationID string `json:"operation_id"`
			Code        string `json:"code"`
			Retry       string `json:"retry"`
		} `json:"error"`
	}
	create := fmt.Sprintf(`{"snapshot_id":%q,"name":"from-archived-snapshot"}`, id)
	call(http.MethodPost, "/v1/restores", "restore-fixture", 0, http.StatusConflict, &waiting, create)
	if waiting.Error.Code != "SNAPSHOT_RETRIEVING" || waiting.Error.SnapshotID != id || waiting.Error.OperationID == "" || waiting.Error.Retry != "poll_operation" {
		t.Fatalf("retrieval response %+v", waiting.Error)
	}
	unarchive := registry.Operation{ID: waiting.Error.OperationID}
	select {
	case <-readStarted:
	case <-ctx.Done():
		t.Fatal("unarchive did not start reading")
	}
	for _, key := range []string{"restore-fixture", "second-restore-fixture"} {
		call(http.MethodPost, "/v1/restores", key, 0, http.StatusConflict, &waiting, create)
		if waiting.Error.OperationID != unarchive.ID || waiting.Error.Code != "SNAPSHOT_RETRIEVING" {
			t.Fatalf("repeat restore returned %+v", waiting.Error)
		}
	}
	var machines int
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM machines WHERE name='from-archived-snapshot'").Scan(&machines); err != nil || machines != 0 {
		t.Fatalf("restore allocated %d machines before retrieval: %v", machines, err)
	}
	configPath := filepath.Join(cfg.StateDir, "fixture.yaml")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(cfg.StateDir, "portable-backup")
	if _, err := maintenance.CreateBackup(ctx, cfg, configPath, backupPath); err != nil {
		t.Fatalf("portable backup of remote Snapshot: %v", err)
	}
	if _, err := maintenance.VerifyBackup(ctx, cfg, backupPath); err != nil {
		t.Fatalf("verify portable backup of remote Snapshot: %v", err)
	}
	getSnapshot("remote")

	mu.Lock()
	saved := objects[checkpointKey]
	delete(objects, checkpointKey)
	mu.Unlock()
	if string(saved) != checkpoint {
		t.Fatalf("verified checkpoint object missing after archive: %q", saved)
	}
	resume()
	failed := settle(unarchive.ID, registry.Failed)
	var transfer snapshots.Transfer
	transferPath := "/v1/operations/" + failed.ID + "/snapshot-transfer"
	call(http.MethodGet, transferPath, "", 0, http.StatusOK, &transfer)
	if transfer.ID != failed.ID || transfer.Attempt != 1 || transfer.ErrorCode != "CLOSURE_MISSING" {
		t.Fatalf("missing object attempt: %+v", transfer)
	}
	call(http.MethodPost, "/v1/restores", "restore-fixture", 0, http.StatusConflict, &waiting, create)
	if waiting.Error.OperationID != unarchive.ID || waiting.Error.Code != "SNAPSHOT_RETRIEVAL_FAILED" {
		t.Fatalf("failed retrieval state %+v", waiting.Error)
	}
	getSnapshot("remote")
	if _, err = os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("failed unarchive published local content: %v", err)
	}

	mu.Lock()
	objects[checkpointKey] = saved
	mu.Unlock()
	readStarted, resume = pauseNextCheckpointRead()
	call(http.MethodPost, "/v1/operations/"+failed.ID+"/retry", "retry-fixture", failed.Version, http.StatusAccepted, &replay)
	if replay.ID != failed.ID {
		t.Fatalf("retry changed original operation ID: %q != %q", replay.ID, failed.ID)
	}
	select {
	case <-readStarted:
	case <-ctx.Done():
		t.Fatal("retried unarchive did not start reading")
	}
	opPath := "/v1/operations/" + unarchive.ID
	call(http.MethodGet, opPath, "", 0, http.StatusOK, &replay)
	call(http.MethodPost, opPath+"/cancel", "cancel-fixture", replay.Version, http.StatusOK, nil)
	resume()
	cancelled := settle(unarchive.ID, registry.Cancelled)
	getSnapshot("remote")
	if _, err := os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("cancelled unarchive published local content: %v", err)
	}
	call(http.MethodPost, opPath+"/retry", "retry-after-cancel", cancelled.Version, http.StatusAccepted, nil)
	settle(unarchive.ID, registry.Succeeded)
	call(http.MethodGet, transferPath, "", 0, http.StatusOK, &transfer)
	if transfer.ID != unarchive.ID || transfer.Attempt != 3 || transfer.BytesTransferred <= 0 || transfer.State != "succeeded" {
		t.Fatalf("reconciled transfer: %+v", transfer)
	}
	localRevision := getSnapshot("both")
	if localRevision <= remoteRevision {
		t.Fatalf("retrieval did not advance snapshot revision: %d <= %d", localRevision, remoteRevision)
	}
	restored, err := os.ReadFile(localPath)
	if err != nil || string(restored) != checkpoint {
		t.Fatalf("retrieved checkpoint differs: %q, %v", restored, err)
	}

	// The portable backup carries a verified local copy even though its saved
	// registry had a remote-only Snapshot. Remove the live copy first.
	var deleted registry.Operation
	call(http.MethodDelete, "/v1/snapshots/"+id, "delete-fixture", localRevision, http.StatusAccepted, &deleted)
	settle(deleted.ID, registry.Succeeded)
	if _, err := os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("deleted Snapshot still has a local file: %v", err)
	}
	cancel()
	<-done
	recoveryCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if _, err := db.SetMaintenance(recoveryCtx, true, "test recovery"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.Storage.Silo = nil
	if _, err := maintenance.RestoreBackup(recoveryCtx, cfg, configPath, backupPath, filepath.Join(cfg.StateDir, "rollback-backup")); err != nil {
		t.Fatalf("restore portable backup with Silo disabled: %v", err)
	}
	recoveredDB, err := registry.Open(recoveryCtx, cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer recoveredDB.Close()
	recoveredCatalog, err := snapshots.Open(recoveredDB, cfg)
	if err != nil {
		t.Fatal(err)
	}
	item, err := recoveredCatalog.Get(recoveryCtx, id)
	if err != nil || item.Residency != "both" {
		t.Fatalf("portable recovery restored residency %q: %v", item.Residency, err)
	}
	if err := recoveredCatalog.Verify(recoveryCtx, item); err != nil {
		t.Fatalf("portable recovery cannot read local Snapshot: %v", err)
	}
	restoredTransfer, err := recoveredCatalog.Transfer(recoveryCtx, unarchive.ID)
	if err != nil || restoredTransfer.State != "cancelled" || restoredTransfer.ErrorCode != "CONTROL_EPOCH_CHANGED" {
		t.Fatalf("portable recovery kept an active transfer in the prior epoch: %+v, %v", restoredTransfer, err)
	}
	if _, err := recoveredDB.SetMaintenance(recoveryCtx, false, "resume restore test"); err != nil {
		t.Fatal(err)
	}
	control, err := recoveredDB.Control(recoveryCtx)
	if err != nil {
		t.Fatal(err)
	}
	recoveredServer := New(lifecycle.New(recoveredDB, rt.NewResolver(archiveFixtureRuntime{}, nil), cfg), recoveredCatalog, nil)
	credentialTx, err := recoveredDB.DB().BeginTx(recoveryCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer credentialTx.Rollback()
	_, recoveryToken, err := recoveredServer.Auth.IssueTokenTx(recoveryCtx, credentialTx, owner, "recovery-create", auth.Scope{Access: auth.AccessManage}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := credentialTx.Commit(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(recoveryCtx, http.MethodPost, "/v1/restores", strings.NewReader(create))
	request.Host = recoveredServer.ManagementHost()
	request.Header.Set("Authorization", "Bearer "+recoveryToken)
	request.Header.Set("If-Control-Epoch", control.ControlEpoch)
	request.Header.Set("Idempotency-Key", "restore-after-retrieval")
	reply := httptest.NewRecorder()
	recoveredServer.ServeHTTP(reply, request)
	var machine registry.Operation
	if err := json.Unmarshal(reply.Body.Bytes(), &machine); err != nil || reply.Code != http.StatusAccepted || machine.Kind != "restore" || machine.MachineID == "" {
		t.Fatalf("retry with available snapshot = %d %s, %v", reply.Code, reply.Body.String(), err)
	}
}
