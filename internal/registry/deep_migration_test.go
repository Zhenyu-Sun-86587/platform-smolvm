package registry_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	"sandbox-platform/migrations"
)

func legacyRegistry(t *testing.T, path string, version int) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	files, err := migrations.Files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		prefix, _, _ := strings.Cut(file.Name(), "_")
		revision, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatal(err)
		}
		if revision > version {
			continue
		}
		body, err := migrations.Files.ReadFile(file.Name())
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(string(body)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestDeepMigrationPreservesPauseEvidence(t *testing.T) {
	for _, version := range []int{2, 1001, 1002} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			testDeepMigrationPreservesPauseEvidence(t, version)
		})
	}
}

func TestPublicDefaultHTTPSMigrationKeepsExistingIngressPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "platform.db")
	legacy := legacyRegistry(t, path, 1059)
	_, err := legacy.Exec(`INSERT INTO meta(id,schema_version,installation_id,control_epoch) VALUES(1,1059,'install','control');
		INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('t','base',1,'image','{}','{}');
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m','private fixture','t',1,0,'stopped','{}','{}',0);
		INSERT INTO machine_ingress VALUES('m',3,'manual',8080,'http',0,2,'sleep_only')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := registry.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var public, ssh bool
	var revision, port int
	var bot string
	err = db.ReadDB().QueryRowContext(t.Context(),
		"SELECT https_public,ssh_enabled,revision,https_port,bot_protection FROM machine_ingress WHERE machine_id='m'").
		Scan(&public, &ssh, &revision, &port, &bot)
	if err != nil || public || ssh || revision != 3 || port != 8080 || bot != "sleep_only" {
		t.Fatalf("reopened old ingress: public=%t ssh=%t rev=%d port=%d bot=%q err=%v", public, ssh, revision, port, bot, err)
	}
}

func TestGuestIngressMigrationPreservesOldGrantsAndCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "platform.db")
	old := legacyRegistry(t, path, 1060)
	old.SetMaxOpenConns(1)
	secret := "sbg_" + strings.Repeat("x", 43)
	digest := sha256.Sum256([]byte(secret))
	_, err := old.Exec(`PRAGMA foreign_keys=ON;
		INSERT INTO meta(id,schema_version,installation_id,control_epoch) VALUES(1,1060,'install','control');
		INSERT INTO principals(id,username,password_hash,created_at) VALUES('owner','owner','hash',1),('gp','gp',NULL,1);
		INSERT INTO installation_owner(singleton,principal_id) VALUES(1,'owner');
		INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('t','base',1,'image','{}','{}');
		INSERT INTO runtime_bundles(id,manifest_digest,manifest_json,verification_status,security_status,created_at)
		VALUES('bundle','digest','{}','verified','unverified',1);
		INSERT INTO runtime_instances(id,lane,runtime_bundle_id,endpoint_key,status,revision,local_instance_id,worker_endpoint_key)
		VALUES('serve','deep','bundle','worker/local-worker/runtime/serve','registered',1,'serve','fixture');
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m_old','m_old','t',1,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id,
			runtime_instance_object_id,incarnation_id,execution_epoch,power_state)
		VALUES('bind','m_old',1,'m_old','current','ns','digest','serve','bundle','object','inc',1,'running');
		UPDATE machines SET current_binding_id='bind' WHERE id='m_old';
		INSERT INTO guest_identities(machine_id,principal_id,owner_principal_id) VALUES('m_old','gp','owner');
		INSERT INTO guest_grants(id,source_machine_id,action,scope,expires_at,revision,maximum_uses,used_count,automatic,managed_access)
		VALUES ('g','m_old','machine.read','self',9999999999999,2,20,3,1,1);
		INSERT INTO guest_credentials(id,digest,grant_id,binding_id,runtime_instance_id,runtime_bundle_id,runtime_object_id,incarnation_id,
			execution_epoch,binding_generation,worker_id,expires_at)
		VALUES('c',?,'g','bind','serve','bundle','object','inc',1,1,'local-worker',9999999999999);
		INSERT INTO guest_call_leases (id,grant_id,expires_at) VALUES('lease','g',9999999999999)`, hex.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	db, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	peer := auth.AttestedGuestContext{MachineID: "m_old", BindingID: "bind", RuntimeInstanceID: "serve", RuntimeBundleID: "bundle",
		RuntimeObjectID: "object", IncarnationID: "inc", ExecutionEpoch: 1, WorkerID: registry.LocalWorkerID, Generation: 1}
	service := auth.New(db)
	granted, err := service.AuthenticateGuest(ctx, peer, secret, auth.GuestRead, peer.MachineID)
	if err != nil || !granted.ManagedAccess || granted.Revision != 2 {
		t.Fatalf("old Guest credential rejected: %+v %v", granted, err)
	}
	var count int
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check").Scan(&count); err != nil || count != 0 {
		t.Fatalf("foreign key check: %d %v", count, err)
	}
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT used_count FROM guest_grants JOIN guest_call_leases ON guest_grants.id=guest_call_leases.grant_id WHERE guest_grants.id='g'").Scan(&count); err != nil || count != 3 {
		t.Fatalf("old use count/lease: %d %v", count, err)
	}
	if err := service.RevokeGuestGrant(ctx, auth.Principal{ID: "owner", Scope: auth.Scope{Access: auth.AccessManage}}, "g", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := service.AuthenticateGuest(ctx, peer, secret, auth.GuestRead, peer.MachineID); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("revoked old credential accepted: %v", err)
	}
}

func testDeepMigrationPreservesPauseEvidence(t *testing.T, version int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "platform.db")
	db := legacyRegistry(t, path, version)
	_, err := db.Exec(`INSERT INTO meta(id,schema_version,installation_id,control_epoch) VALUES(1,?,'install','control');
		INSERT INTO principals (id, username, created_at) VALUES ('integration-service','service',1);
		INSERT INTO principals (id, username, password_hash, created_at) VALUES ('owner-id','owner','stored-hash',2);
		INSERT INTO events (control_epoch,type,payload_json,created_at,audit)
		VALUES ('control','auth','{"action":"owner_created","principal_id":"owner-id"}',2,1);
		INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('t','base',1,'image','{}','{}');
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m','vm','t',1,1,'paused','{}','{"enabled":true,"timeout_seconds":17}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,observed_state,runtime_pause_id,pause_status)
		VALUES('b','m',1,'vm','current','tasks','digest','paused','pause-v1','active')`, version)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	control, err := store.Control(ctx)
	if err != nil || control.SchemaVersion < 1020 || control.ControlEpoch != "control" {
		t.Fatal(control, err)
	}
	owner, err := auth.New(store).Bootstrap(ctx, "owner", "existing-password")
	if err != nil || owner.ID != "owner-id" {
		t.Fatal(owner, err)
	}
	if id, err := store.OwnerID(ctx); err != nil || id != owner.ID {
		t.Fatal(id, err)
	}
	b, err := store.GetBinding(ctx, "b")
	if err != nil || b.WorkerID != registry.LocalWorkerID || !b.BundleRoute().Legacy() || b.PowerState != "unknown" ||
		b.RuntimePauseID != "pause-v1" || b.PauseStatus != "active" || b.ObservedState != "paused" {
		t.Fatal(b, err)
	}
	idle, err := store.LifecyclePolicy(ctx, "m")
	if err != nil || idle.Source != "legacy" || idle.Desired.AutoStandby || !idle.Desired.AutoHibernate ||
		idle.Desired.HibernateAfter != 17 || idle.Desired.PressureReclaim != "disabled" || idle.AppliedRevision != 0 {
		t.Fatalf("legacy idle policy %+v, %v", idle, err)
	}
}

func TestMigrationReconfirmsOnlyImplicitLegacyPressurePolicies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "platform.db")
	db := legacyRegistry(t, path, 1017)
	_, err := db.Exec(`INSERT INTO meta(id,schema_version,installation_id,control_epoch) VALUES(1,1017,'install','control');
		INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('tpl','base',1,'image','{}','{}')`)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		id, source, desired, overrides, expectedPressure  string
		previousApplied, expectedDesired, expectedApplied int64
	}{
		{"applied", "legacy", `{"pressure_reclaim":"idle_only"}`, "{}", "disabled", 5, 6, 0},
		{"pending", "legacy", `{"pressure_reclaim":"idle_only"}`, "{}", "disabled", 4, 6, 0},
		{"explicit", "legacy", `{"pressure_reclaim":"idle_only"}`, `{"pressure_reclaim":"idle_only"}`, "idle_only", 5, 5, 5},
		{"disabled", "legacy", `{"pressure_reclaim":"disabled"}`, "{}", "disabled", 5, 5, 5},
		{"modern", "override", `{"pressure_reclaim":"idle_only"}`, "{}", "idle_only", 5, 5, 5},
	}
	for _, row := range tests {
		_, err = db.Exec(`INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
			VALUES(?,?,'tpl',1,1,'running','{}','{"enabled":true,"timeout_seconds":17}',0)`, row.id, row.id)
		if err == nil {
			_, err = db.Exec(`INSERT INTO machine_lifecycle_policies(
				machine_id,source,desired_revision,applied_revision,desired_json,overrides_json,applied_json,last_operation,worker_status)
				VALUES(?,?,5,?,?,?,?, 'original-op','{"power":"RUNNING"}')`,
				row.id, row.source, row.previousApplied, row.desired, row.overrides, row.desired)
		}
		if err != nil {
			t.Fatal(row.id, err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, row := range tests {
		p, err := store.LifecyclePolicy(ctx, row.id)
		if err != nil || p.Source != row.source || p.LastOperation != "original-op" || p.DesiredRevision != row.expectedDesired ||
			p.AppliedRevision != row.expectedApplied || p.Desired.PressureReclaim != row.expectedPressure {
			t.Fatalf("%s: policy %+v, %v", row.id, p, err)
		}
		if row.expectedApplied == 0 && (p.Applied != nil || p.Worker != nil) {
			t.Fatalf("%s retained an acknowledgement for replaced policy: %+v", row.id, p)
		}
	}
}

func TestDeepMigrationKeepsAmbiguousLegacyOwnerUnassigned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "platform.db")
	db := legacyRegistry(t, path, 2)
	digest := sha256.Sum256([]byte("legacy-test-secret"))
	_, err := db.Exec(`INSERT INTO meta(id,schema_version,installation_id,control_epoch) VALUES(1,2,'install','control');
		INSERT INTO principals(id,username,password_hash,created_at) VALUES
			('p_first','first','stored-hash-1',1), ('p_second','second','stored-hash-2',2);
		INSERT INTO credentials(id,principal_id,kind,digest,scope_json,created_at)
		VALUES ('token','p_second','api_token',?,'{"access":"read"}',2);`, hex.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.OwnerID(ctx); !errors.Is(err, registry.ErrOwnerUnverified) {
		t.Fatal(err)
	}
	a := auth.New(store)
	if _, err := a.Bootstrap(ctx, "third", "password"); !errors.Is(err, registry.ErrOwnerUnverified) {
		t.Fatal(err)
	}
	var count int
	if err := store.ReadDB().QueryRowContext(ctx, `SELECT count(*) FROM principals`).Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	if p, err := a.Authenticate(ctx, "legacy-test-secret"); err != nil || p.ID != "p_second" || p.Scope.Access != auth.AccessRead {
		t.Fatal(p, err)
	}
}

func TestRejectOtherRouteSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version=3"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err := registry.Open(context.Background(), path); err == nil {
		store.Close()
		t.Fatal("accepted a Phase 2 registry")
	}
}

func TestHistoricalRegistryRollsBackFailedBundleSecurityMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "platform.db")
	db := legacyRegistry(t, path, 2)
	_, err := db.Exec(`INSERT INTO meta(id,schema_version,installation_id,control_epoch) VALUES(1,2,'install','control');
		INSERT INTO principals(id,username,created_at) VALUES('historical','historical',1);
		CREATE TABLE runtime_bundle_security(injected_failure INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if store, err := registry.Open(ctx, path); err == nil {
		store.Close()
		t.Fatal("expected the final migration to fail")
	}
	var version, metadata, historical, earlierTables int
	for query, value := range map[string]*int{
		"PRAGMA user_version":                                             &version,
		"SELECT schema_version FROM meta WHERE id=1":                      &metadata,
		"SELECT COUNT(*) FROM principals WHERE id='historical'":           &historical,
		"SELECT COUNT(*) FROM sqlite_master WHERE name='runtime_bundles'": &earlierTables,
	} {
		if err := db.QueryRow(query).Scan(value); err != nil {
			t.Fatal(err)
		}
	}
	if version != 2 || metadata != 2 || historical != 1 || earlierTables != 0 {
		t.Fatalf("migration left partial effects: version=%d metadata=%d historical=%d tables=%d", version, metadata, historical, earlierTables)
	}
	if _, err := db.Exec("DROP TABLE runtime_bundle_security"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	control, err := store.Control(ctx)
	if err != nil || control.SchemaVersion < 1014 || control.ControlEpoch != "control" {
		t.Fatal(control, err)
	}
}

func TestDesktopServiceUpgradeAndFork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "platform.db")
	db := legacyRegistry(t, path, 1053)
	_, err := db.Exec(`INSERT INTO meta(id,schema_version,installation_id,control_epoch) VALUES(1,1053,'install','control');
 INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('desktop','desktop',1,'image','{"boot_mode":"system","desktop_profile":"computer-use-v1"}','{}');
 INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
 VALUES ('old','old','desktop',1,0,'stopped','{}','{}',0),('custom','custom','desktop',1,0,'stopped','{}','{}',0);
 INSERT INTO services(id,machine_id,name,revision,kind,guest_port,readiness_json,access_json,enabled)
 VALUES ('manual','custom','my-vnc',4,'vnc',5900,'{}','{"private":true}',0)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := registry.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, err = store.DB().Exec(`INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
 SELECT 'fork','fork',template_id,1,0,'stopped',spec_json,idle_policy_json,0 FROM machines WHERE id='old'`)
	if err != nil {
		t.Fatal(err)
	}
	var enabled, manual int
	err = store.ReadDB().QueryRow(`SELECT count(*) FROM services WHERE machine_id IN ('old','fork') AND kind='vnc' AND enabled=1 AND guest_port=5900 AND public_host IS NULL AND public_port IS NULL`).Scan(&enabled)
	if err != nil || enabled != 2 {
		t.Fatal(enabled, err)
	}
	err = store.ReadDB().QueryRow(`SELECT count(*) FROM services WHERE machine_id='custom' AND (id<>'manual' OR enabled<>0 OR revision<>4)`).Scan(&manual)
	if err != nil || manual != 0 {
		t.Fatal(manual, err)
	}
}
