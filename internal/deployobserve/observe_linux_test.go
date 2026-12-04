//go:build linux && cgo

package deployobserve

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"sandbox-platform/internal/registry"
)

func TestObserveLegacyStateAndRoleScopedCapabilities(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config.yaml")
	marker := filepath.Join(root, ".installed")
	lock := filepath.Join(root, ".release.lock")
	writeFixture(t, config, "secret: never-print-this\n")
	writeFixture(t, marker, "")
	releaseManifest := filepath.Join(root, "releases", "1.2.3", "release-manifest.json")
	writeFixture(t, releaseManifest, `{"version":"1.2.3","schema_version":1041}`)
	if err := os.Symlink(filepath.Dir(releaseManifest), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, lock, "")
	fd, err := os.Open(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	if err := unix.Flock(int(fd.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer unix.Flock(int(fd.Fd()), unix.LOCK_UN)
	artifact := filepath.Join(root, "release-artifact")
	writeFixture(t, artifact, "controlled artifact")
	target := Target{ID: "proxy-qa", Role: "proxy", Paths: Paths{
		Root: root, Config: config, Data: filepath.Join(root, "missing-data"), UnitDir: root, Lock: lock, InstallState: marker,
	}, Artifacts: []Artifact{{ID: "proxy-build", Path: artifact}}}
	observation, err := Observe(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	if observation.Install.State != Present || observation.Install.Revision != "1.2.3" {
		t.Fatalf("legacy install not detected: %+v", observation.Install)
	}
	if observation.Lock.State != Present || !observation.Lock.Held {
		t.Fatalf("held flock not detected: %+v", observation.Lock)
	}
	paths := make(map[string]Path)
	for _, path := range observation.Paths {
		paths[path.Kind] = path
	}
	if paths["config"].Digest != digestBytes([]byte("secret: never-print-this\n")) || paths["data"].State != Missing ||
		paths["artifact"].ID != "proxy-build" || paths["artifact"].Digest != digestBytes([]byte("controlled artifact")) {
		t.Fatalf("unexpected path evidence: %+v", paths)
	}
	if len(observation.Capabilities) != 1 || observation.Capabilities[0].ID != "architecture" {
		t.Fatalf("proxy got non-role probes: %+v", observation.Capabilities)
	}
	data, err := json.Marshal(observation)
	if err != nil || strings.Contains(string(data), "never-print-this") {
		t.Fatalf("config leaked into observation: %s, %v", data, err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if partial := observeInstall(marker, root); partial.State != Unknown {
		t.Fatalf("partial installation mistaken for fresh state: %+v", partial)
	}
}

func TestWorkerCatalogReferencesAndJournalNeverModified(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "catalog.sqlite")
	history := filepath.Join(root, "runtime")
	older := writeBundle(t, history, "reader:worker-old", "first")
	current := writeBundle(t, history, "reader:worker-new", "second")
	createWorkerCatalog(t, path, older.Digest)
	backups := filepath.Join(root, "backups")
	writeFixture(t, filepath.Join(backups, "save-1", "backup-manifest.json"),
		`{"format":2,"backup_id":"save-1","native_closures":[{"bundle_digest":"`+older.Digest+`","state_reader_id":"reader:worker-old"}]}`)
	target := Target{ID: "worker-qa", Role: "worker", Paths: Paths{WorkerDB: path, BundleHistory: history, Backups: backups},
		Bundle: current}
	observed, err := Observe(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	if observed.Bundle.State != Present || observed.WorkerSchema == nil || observed.WorkerSchema.Version != 34 ||
		observed.ReaderReferencesState.State != Present || observed.ReaderHistory.State != Present || observed.WorkerActivity != "active" {
		t.Fatalf("unexpected observation: %+v", observed)
	}
	for _, kind := range []string{"worker-statepoint", "worker-backup", "worker-execution", "backup-manifest"} {
		if !slices.ContainsFunc(observed.ReaderReferences, func(ref Reference) bool {
			return ref.Kind == kind && ref.BundleDigest == older.Digest && ref.ReaderID == older.ReaderID
		}) {
			t.Errorf("missing exact %s: %+v", kind, observed.ReaderReferences)
		}
	}
	if _, err := os.Stat(path + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("observation created SQLite shared memory: %v", err)
	}

	db := openTestDB(t, path)
	defer db.Close()
	execTestSQL(t, db, "PRAGMA journal_mode=WAL; INSERT INTO executions VALUES ('new','unknown',?)", older.Digest)
	wal := path + "-wal"
	walBefore, err := os.ReadFile(wal)
	if err != nil || len(walBefore) == 0 {
		t.Fatalf("fixture WAL missing: %v", err)
	}
	shm := path + "-shm"
	shmBefore, err := os.Stat(shm)
	if err != nil {
		t.Fatal(err)
	}
	shmBytesBefore, err := os.ReadFile(shm)
	if err != nil {
		t.Fatal(err)
	}
	unavailable, err := Observe(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	if unavailable.WorkerSchema.State != Unknown || unavailable.ReaderReferencesState.State != Unknown || unavailable.WorkerActivity != Unknown {
		t.Fatalf("potentially stale observation became authoritative: %+v", unavailable)
	}
	walAfter, err := os.ReadFile(wal)
	if err != nil || string(walBefore) != string(walAfter) {
		t.Fatalf("read-only observation modified WAL: %v", err)
	}
	shmAfter, err := os.Stat(shm)
	if err != nil || !os.SameFile(shmBefore, shmAfter) {
		t.Fatalf("read-only observation replaced shared memory: %v", err)
	}
	shmBytesAfter, err := os.ReadFile(shm)
	if err != nil || !bytes.Equal(shmBytesBefore, shmBytesAfter) {
		t.Fatalf("read-only observation changed shared memory bytes: %v", err)
	}
}

func TestManagedCatalogReadsCommittedWALWithoutTouchingLiveFiles(t *testing.T) {
	root := t.TempDir()
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	path := filepath.Join(root, "catalog.sqlite")
	history := filepath.Join(root, "history")
	reader := writeBundle(t, history, "reader:wal", "runtime")
	createWorkerCatalog(t, path, reader.Digest)
	db := openTestDB(t, path)
	defer db.Close()
	execTestSQL(t, db, `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
		BEGIN;
		UPDATE executions SET phase='exited';
		`+workerSchema38ReaderTables+`
		PRAGMA user_version=39;
		COMMIT`)
	ticket, err := json.Marshal(map[string]map[string]string{
		"source": {"bundle_digest": reader.Digest, "reader_id": reader.ReaderID},
	})
	if err != nil {
		t.Fatal(err)
	}
	execTestSQL(t, db, "INSERT INTO machine_migrations VALUES ('wal-only',?,'source','held')", string(ticket))
	type liveFile struct {
		path string
		info os.FileInfo
		data []byte
	}
	var live []liveFile
	for _, filename := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(filename)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filename)
		if err != nil || len(data) == 0 {
			t.Fatalf("missing live file contents in %s: %v", filename, err)
		}
		live = append(live, liveFile{filename, info, data})
	}
	target := Target{ID: "worker-fixture", Role: "worker", CatalogWAL: true,
		Paths: Paths{WorkerDB: path, BundleHistory: history}}
	observed, err := Observe(t.Context(), target)
	if err != nil || observed.WorkerSchema == nil || observed.WorkerSchema.State != Present ||
		observed.WorkerSchema.Version != 39 || observed.WorkerActivity != "active" ||
		!slices.ContainsFunc(observed.ReaderReferences, func(ref Reference) bool {
			return ref.Kind == "worker-migration-source" && ref.ID == "wal-only" && ref.BundleDigest == reader.Digest && ref.ReaderID == reader.ReaderID
		}) {
		t.Fatalf("uncheckpointed schema or reader evidence was lost: %v, %+v", err, observed)
	}
	for _, file := range live {
		info, err := os.Stat(file.path)
		if err != nil || !os.SameFile(file.info, info) {
			t.Fatalf("observation replaced %s: %v", file.path, err)
		}
		// SQLite's live writer can update the SHM mtime lazily through mmap.
		if file.path != path+"-shm" && !sameCatalogStamp(file.info, info) {
			t.Fatalf("observation replaced or modified %s: %v", file.path, err)
		}
		data, err := os.ReadFile(file.path)
		if err != nil || !bytes.Equal(file.data, data) {
			t.Fatalf("observation changed bytes in %s: %v", file.path, err)
		}
	}
	entries, err := os.ReadDir(scratch)
	if err != nil || len(entries) != 0 {
		t.Fatalf("catalog observation left scratch files: %v, %v", entries, err)
	}
	writeFixture(t, path+"-journal", "rollback journal")
	blocked, err := Observe(t.Context(), target)
	if err != nil || blocked.WorkerSchema.State != Unknown || blocked.WorkerActivity != Unknown ||
		!strings.Contains(blocked.WorkerSchema.Detail, "rollback journal") {
		t.Fatalf("rollback journal was not rejected: %v, %+v", err, blocked)
	}
}

func TestPlatformCurrentSchemaAndStandaloneReaderSecurity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "platform.db")
	store, err := registry.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	control, err := store.Control(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	digest := digestBytes([]byte("revoked-current-reader"))
	execTestSQL(t, store.DB(), `INSERT INTO runtime_bundles(id,manifest_digest,manifest_json,verification_status,security_status,created_at)
		VALUES (?,?,'{"contracts":{"state_reader_id":"reader:revoked"}}','verified','revoked',1)`, digest, digest)
	execTestSQL(t, store.DB(), `INSERT INTO runtime_bundle_refs(bundle_id,owner_kind,owner_id) VALUES (?,'backup','backup-pin')`, digest)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	target := Target{ID: "control-qa", Role: "control", Paths: Paths{PlatformDB: path}}
	o, err := Observe(t.Context(), target)
	if err != nil || o.PlatformSchema == nil || o.PlatformSchema.State != Present || o.PlatformSchema.Version != control.SchemaVersion {
		t.Fatalf("platform schema did not observe: %+v, %v", o, err)
	}
	if len(o.ReaderReferences) != 1 || o.ReaderReferences[0].ReaderID != "reader:revoked" ||
		len(o.Readers) != 1 || o.Readers[0].State != Missing || o.Readers[0].Security != "revoked" {
		t.Fatalf("registry security and remote reader pin were lost: %+v", o)
	}
	for _, version := range []int{1061, 1062, 1065, 0} {
		db := openTestDB(t, path)
		execTestSQL(t, db, fmt.Sprintf("PRAGMA user_version=%d", version))
		execTestSQL(t, db, "UPDATE meta SET schema_version=?", version)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		unknown, err := Observe(t.Context(), target)
		if err != nil || unknown.PlatformSchema == nil || unknown.PlatformSchema.State != Unknown ||
			unknown.ReaderReferencesState.State != Unknown || len(unknown.ReaderReferences) != 0 ||
			!strings.Contains(unknown.PlatformSchema.Detail, "catalog schema or reader records") {
			t.Fatalf("unsupported Platform schema %d trusted: schema=%+v, observation=%+v, error=%v", version, unknown.PlatformSchema, unknown, err)
		}
	}
}

func TestWorkerCatalogRetainsMigrationAndHistoricalDiskReaders(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "worker.sqlite")
	history := filepath.Join(root, "bundles")
	old := writeBundle(t, history, "reader:worker-old", "legacy runtime")
	createWorkerCatalog(t, dbPath, old.Digest)
	db := openTestDB(t, dbPath)
	defer db.Close()
	execTestSQL(t, db, `PRAGMA user_version=39;
		UPDATE executions SET phase='exited';`+workerSchema38ReaderTables)
	ticket, err := json.Marshal(map[string]map[string]string{
		"target": {"bundle_digest": old.Digest, "reader_id": old.ReaderID},
	})
	if err != nil {
		t.Fatal(err)
	}
	execTestSQL(t, db, "INSERT INTO machine_migrations VALUES ('held-target',?,'target','ready')", string(ticket))
	target := Target{ID: "worker-fixture", Role: "worker", Paths: Paths{WorkerDB: dbPath, BundleHistory: history}}
	for _, version := range []int{39, 40, 41, 42, 43, 44, 45, 46} {
		switch version {
		case 40:
			execTestSQL(t, db, `PRAGMA user_version=40;
				CREATE TABLE migration_volume_returns(migration_id,volume_id,prior_head);
				INSERT INTO resources VALUES ('old-head','an-operation');
				INSERT INTO migration_volume_returns VALUES ('held-target','disk','old-head')`)
			execTestSQL(t, db, "INSERT INTO disk_backups VALUES ('retained-backup',?,0)", old.Digest)
		case 41:
			execTestSQL(t, db, `PRAGMA user_version=41;
				CREATE TABLE machine_migration_prewarms(
					migration_id TEXT PRIMARY KEY,
					source_proof TEXT NOT NULL,
					vcpus INTEGER NOT NULL,
					memory_mib INTEGER NOT NULL,
					storage_bytes INTEGER NOT NULL,
					reserved_until INTEGER NOT NULL,
					import_json TEXT
				);
				INSERT INTO machine_migration_prewarms VALUES ('held-target','proof-1',1,512,2147483648,9999999999,NULL)`)
		case 42:
			execTestSQL(t, db, `PRAGMA user_version=42;
				CREATE TABLE verified_block_digests(
					resource_id TEXT PRIMARY KEY,
					bundle_digest TEXT NOT NULL,
					spec_digest TEXT NOT NULL,
					descriptor_digest TEXT NOT NULL,
					capacity_bytes INTEGER NOT NULL,
					file_bytes INTEGER NOT NULL,
					content_sha256 TEXT NOT NULL,
					durable_identity TEXT NOT NULL,
					ctime_sec INTEGER NOT NULL,
					ctime_nsec INTEGER NOT NULL,
					mtime_sec INTEGER NOT NULL,
					mtime_nsec INTEGER NOT NULL
				);
				INSERT INTO verified_block_digests VALUES ('old-head',?,'sha256:aa','sha256:bb',4096,4096,'sha256:cc','handle-v1:1:2:3:4',1,0,1,0)`, old.Digest)
		case 43:
			execTestSQL(t, db, `PRAGMA user_version=43;
				CREATE TABLE statepoint_restore_leases(capture_id TEXT PRIMARY KEY, reader_identity TEXT)`)
		case 44:
			execTestSQL(t, db, `PRAGMA user_version=44;
				CREATE TABLE managed_fork_children(operation_id TEXT PRIMARY KEY, hostname TEXT)`)
		case 45:
			execTestSQL(t, db, `PRAGMA user_version=45;
				ALTER TABLE managed_fork_children ADD COLUMN network_policy TEXT CHECK(network_policy IS NULL OR json_valid(network_policy));
				INSERT INTO managed_fork_children VALUES ('network-fork','child','{"isolated":true,"networks":[]}');
				CREATE TABLE network_memberships(instance_id TEXT PRIMARY KEY, isolated INTEGER NOT NULL DEFAULT 0 CHECK(isolated IN (0,1)));
				INSERT INTO network_memberships VALUES ('isolated-instance',1)`)
		case 46:
			execTestSQL(t, db, `PRAGMA user_version=46;
				CREATE TABLE product_volume_attachments(attachment_id TEXT PRIMARY KEY, generation_id TEXT REFERENCES resources(resource_id));
				CREATE TABLE product_volume_original_reads(attachment_id TEXT PRIMARY KEY REFERENCES product_volume_attachments(attachment_id));
				INSERT INTO resources VALUES ('sealed-original','an-operation');
				INSERT INTO product_volume_attachments VALUES ('original-read','sealed-original');
				INSERT INTO product_volume_original_reads VALUES ('original-read');
				INSERT INTO root_refs VALUES ('active','sealed-original')`)
		}
		observed, err := Observe(t.Context(), target)
		if err != nil || observed.WorkerSchema == nil || observed.WorkerSchema.State != Present || observed.WorkerSchema.Version != version ||
			observed.WorkerActivity != "active" || !slices.ContainsFunc(observed.ReaderReferences, func(ref Reference) bool {
			return ref.Kind == "worker-migration-target" && ref.ID == "held-target" && ref.BundleDigest == old.Digest && ref.ReaderID == old.ReaderID
		}) {
			t.Fatalf("schema %d pending migration did not pin its reader: %v, %+v", version, err, observed)
		}
		if version >= 40 && !slices.ContainsFunc(observed.ReaderReferences, func(ref Reference) bool {
			return ref.Kind == "worker-migration-return-head" && ref.ID == "held-target:disk" && ref.BundleDigest == old.Digest
		}) {
			t.Fatalf("schema %d pending volume return did not retain its old reader: %+v", version, observed)
		}
		if version == 46 && !slices.ContainsFunc(observed.ReaderReferences, func(ref Reference) bool {
			return ref.Kind == "worker-resource" && ref.ID == "sealed-original" && ref.BundleDigest == old.Digest && ref.ReaderID == old.ReaderID
		}) {
			t.Fatalf("original read attachment did not retain its sealed generation reader: %+v", observed)
		}
	}
	execTestSQL(t, db, "UPDATE machine_migrations SET state='complete'; DELETE FROM migration_volume_returns")
	observed, err := Observe(t.Context(), target)
	if err != nil || observed.WorkerActivity != "idle" || slices.ContainsFunc(observed.ReaderReferences, func(ref Reference) bool {
		return ref.Kind == "worker-migration-target" || ref.Kind == "worker-migration-return-head"
	}) || !slices.ContainsFunc(observed.ReaderReferences, func(ref Reference) bool {
		return ref.Kind == "worker-disk-backup" && ref.ID == "retained-backup" && ref.BundleDigest == old.Digest
	}) {
		t.Fatalf("terminal migration or retained disk backup misreported: %v, %+v", err, observed)
	}
	for _, version := range []int{47, 0} {
		execTestSQL(t, db, fmt.Sprintf("PRAGMA user_version=%d", version))
		unknown, err := Observe(t.Context(), target)
		if err != nil || unknown.WorkerSchema == nil || unknown.WorkerSchema.State != Unknown ||
			unknown.ReaderReferencesState.State != Unknown || unknown.WorkerActivity != Unknown ||
			len(unknown.ReaderReferences) != 0 || !strings.Contains(unknown.WorkerSchema.Detail, "catalog schema or reader records") {
			t.Fatalf("unsupported Worker schema %d trusted: %v, %+v", version, err, unknown)
		}
	}
}

func TestBundleVerificationRejectsTamperingAndReaderMismatch(t *testing.T) {
	bundle := writeBundle(t, t.TempDir(), "pinned-reader", "fixture")
	if result := observeBundle(t.Context(), bundle.Manifest, &bundle, true); result.State != Present {
		t.Fatalf("not accepted: %+v", result)
	}
	mismatch := bundle
	mismatch.ReaderID = "other-reader"
	if result := observeBundle(t.Context(), bundle.Manifest, &mismatch, false); result.State != Mismatch {
		t.Fatalf("reader mismatch accepted: %+v", result)
	}
	artifact := filepath.Join(filepath.Dir(bundle.Manifest), "artifact.bin")
	if err := os.Chmod(artifact, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifact, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(artifact, 0444); err != nil {
		t.Fatal(err)
	}
	if result := observeBundle(t.Context(), bundle.Manifest, &bundle, true); result.State != Mismatch {
		t.Fatalf("tampered artifact accepted: %+v", result)
	}
}

func TestFixtureBindsObservationToVMEndpointAndProbeSelection(t *testing.T) {
	target := Target{ID: "worker-fixture", Role: "worker", SSHAddress: "operator@worker.example.test:22",
		Units: []string{"b.service", "a.service"}, Worker: &WorkerProfile{OverlayDomains: []string{"qa-domain"}}}
	jsonPath := filepath.Join(t.TempDir(), "observations.json")
	input := Fixture{Format: 1, Targets: map[string]Observation{target.ID: {
		TargetFingerprint: Fingerprint(target), Lock: Lock{Evidence: Evidence{State: Present}, Held: true},
	}}}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, jsonPath, string(raw))
	read, err := OpenFixture(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(target.Units)
	o, err := read.Observe(context.Background(), target)
	if err != nil || !o.Lock.Held {
		t.Fatalf("matching evidence was rejected: %+v, %v", o, err)
	}
	other := target
	other.SSHAddress = "operator@other.example.test:22"
	if _, err := read.Observe(t.Context(), other); err == nil {
		t.Fatal("accepted recorded observation after SSH endpoint changed")
	}
	other = target
	other.Worker = &WorkerProfile{}
	if _, err := read.Observe(t.Context(), other); err == nil {
		t.Fatal("accepted recorded observation after enabled domain changed")
	}
}

func TestKernelABIMarkerAndEnabledOverlaySelection(t *testing.T) {
	validMarker := []byte("abi_id=smolvm_cow_v1\nsyscall_nr=500\nlayout_sha256=03e38c51fd9ac381993e22a9e9116060a0d867f39da57de3b717a2c6fa3a37a2\n")
	if actual := parseKernelABI(validMarker, "smolvm_cow_v1"); actual.State != Present {
		t.Fatal(actual)
	}
	if actual := parseKernelABI(validMarker, "smolvm_cow_v2"); actual.State != Mismatch {
		t.Fatal(actual)
	}
	if actual := parseKernelABI([]byte("smolvm_cow_v1"), "smolvm_cow_v1"); actual.State != Unknown {
		t.Fatal(actual)
	}
	worker := &WorkerProfile{NetworkNamespace: "/run/netns/fixture", OverlayConfig: filepath.Join(t.TempDir(), "overlay.json")}
	if actual := observeWorker(t.Context(), "worker-a", worker, nil); slices.ContainsFunc(actual, func(c Capability) bool { return c.Domain != "" }) {
		t.Fatalf("disabled Worker overlay was inspected: %+v", actual)
	}
	worker.OverlayDomains = []string{"domain-a"}
	writeFixture(t, worker.OverlayConfig, `{"version":1,"worker_id":"other-worker","route_domain_id":"domain-a","worker_namespace":"/run/netns/fixture"}`)
	capabilities := observeWorker(t.Context(), "worker-a", worker, nil)
	if !slices.ContainsFunc(capabilities, func(c Capability) bool {
		return c.ID == "wireguard-config" && c.State == Mismatch && c.Domain == "domain-a"
	}) || !slices.ContainsFunc(capabilities, func(c Capability) bool {
		return c.ID == "wireguard-namespace" && c.State == Unknown && c.Domain == "domain-a"
	}) {
		t.Fatalf("unauthorized Worker overlay accepted: %+v", capabilities)
	}
}

func writeFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func writeBundle(t *testing.T, root, reader, artifact string) BundlePin {
	t.Helper()
	doc := map[string]any{
		"schema": "RuntimeBundle/1", "platform": "linux-x86_64", "contracts": map[string]string{"state_reader_id": reader},
		"artifacts": []map[string]any{{
			"path": "artifact.bin", "sha256": strings.TrimPrefix(digestBytes([]byte(artifact)), "sha256:"), "size": len(artifact),
		}},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	sum := digestBytes(raw)
	doc["bundle_digest"] = sum
	raw, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, strings.TrimPrefix(sum, "sha256:"))
	manifest := filepath.Join(parent, manifestName)
	file := filepath.Join(parent, "artifact.bin")
	writeFixture(t, manifest, string(raw))
	writeFixture(t, file, artifact)
	for _, path := range []string{manifest, file} {
		if err := os.Chmod(path, 0444); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(parent, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
	return BundlePin{Manifest: manifest, Digest: sum, ReaderID: reader}
}

func openTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func execTestSQL(t *testing.T, db *sql.DB, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(sql, args...); err != nil {
		t.Fatal(err)
	}
}

const workerSchema38ReaderTables = `
	CREATE TABLE bucket_block_bases(resource_id,bundle_digest);
	CREATE TABLE machine_migrations(migration_id,ticket_json,side,state);
	CREATE TABLE disk_backups(backup_id,bundle_digest,deleted);
	CREATE TABLE bucket_machine_storage(instance_id,bundle_digest,backend);
	CREATE TABLE bucket_storage_attempts(attempt_id,bundle_digest,phase);
	CREATE TABLE bucket_online_bases(resource_id,bundle_digest);
`

func createWorkerCatalog(t *testing.T, path, digest string) {
	t.Helper()
	db := openTestDB(t, path)
	defer db.Close()
	execTestSQL(t, db, `PRAGMA user_version=34;
		CREATE TABLE executions(incarnation_id, phase, bundle_digest);
		CREATE TABLE operations(operation_id, phase, bundle_digest);
		CREATE TABLE statepoints(capture_id, operation_id, phase);
		CREATE TABLE native_backup_imports(capture_id, state_reader_id);
		CREATE TABLE lifecycle_policies(instance_id, bundle_digest);
		CREATE TABLE root_refs(state, resource_id);
		CREATE TABLE resource_edges(owner_resource_id, child_resource_id);
		CREATE TABLE resources(resource_id, created_by_operation);
		CREATE TABLE native_backup_exports(backup_id, bundle_digest, phase, manifest_json, selection_json)`)
	execTestSQL(t, db, "INSERT INTO executions VALUES ('old-execution','registered',?)", digest)
	execTestSQL(t, db, "INSERT INTO operations VALUES ('an-operation','COMPLETED',?)", digest)
	execTestSQL(t, db, "INSERT INTO statepoints VALUES ('capture','an-operation','hibernated')")
	execTestSQL(t, db, `INSERT INTO native_backup_exports VALUES ('worker-save',?,'pinned','{"state_reader_id":"reader:worker-old"}','{}')`, digest)
}
