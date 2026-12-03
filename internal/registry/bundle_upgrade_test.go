package registry_test

import (
	"errors"
	"testing"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestOfflineRuntimeBundleUpgrade(t *testing.T) {
	f := placementDB(t)
	ctx := t.Context()
	old := rt.BundleRoute{InstanceID: "serve", BundleID: "A"}
	next := old
	next.BundleID = "B"
	const endpoint = "/run/test.sock"
	if err := f.db.RegisterRuntime(ctx, old, endpoint, []byte(`{"bundle_digest":"A"}`)); err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`{"bundle_digest":"B"}`)
	if err := f.db.RegisterRuntime(ctx, next, endpoint, manifest); !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("unauthorized registration: %v", err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.db.DB().ExecContext(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m','kept','template',4,1,'stopped','{"resources":{}}','{}',0)`)
	exec(`INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id,power_state)
		VALUES('b','m',1,'existing','current','ns','hash','serve','A','running')`)
	exec(`UPDATE machines SET current_binding_id='b' WHERE id='m'`)
	exec(`INSERT INTO runtime_bundle_refs VALUES('A','binding','b'),('A','snapshot','history')`)
	exec(`INSERT INTO volumes VALUES('v',?,'disk','serve','A',1,'available','{}',1)`, f.actor)
	exec(`INSERT INTO artifact_placements VALUES('serve','image','selfhost-system-root',4096,1)`)
	exec(`UPDATE meta SET settings_json='{"keep":42}'`)
	upgrade := func(previous string) error { return f.db.UpgradeRuntimeBundle(ctx, next, endpoint, previous, manifest) }
	if err := upgrade("A"); !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("running: %v", err)
	}
	exec(`UPDATE runtime_bindings SET power_state='stopped' WHERE id='b'`)
	exec(`INSERT INTO operations(id,control_epoch,binding_generation,kind,state,stage,request_json,effect,created_at,updated_at,heavy)
		VALUES('op',?,0,'create','observing','worker','{}','unknown',1,1,0)`, f.epoch)
	if err := upgrade("A"); !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("pending: %v", err)
	}
	exec(`UPDATE operations SET state='succeeded'`)
	exec(`INSERT INTO warm_pool_slots(name,route_json,launch_json) VALUES('warm','{"InstanceID":"serve","BundleID":"A"}','{}')`)
	if err := upgrade("A"); !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("undrained slot: %v", err)
	}
	exec(`UPDATE warm_pool_slots SET claimed_operation='@retired'`)
	if err := upgrade("wrong"); !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("wrong source: %v", err)
	}
	exec(`CREATE TRIGGER fail_volume BEFORE UPDATE ON volumes BEGIN SELECT RAISE(ABORT,'injected'); END`)
	if err := upgrade("A"); err == nil {
		t.Fatal("partial migration succeeded")
	}
	exec(`DROP TRIGGER fail_volume`)
	if err := upgrade("A"); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RegisterRuntime(ctx, next, endpoint, manifest); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RegisterRuntime(ctx, old, endpoint, []byte("{}")); !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("normal startup accepted old pin: %v", err)
	}
	for _, q := range []string{
		`SELECT runtime_bundle_id='B' AND revision=2 FROM runtime_instances WHERE id='serve'`,
		`SELECT runtime_bundle_id='B' AND power_state='stopped' FROM runtime_bindings WHERE id='b'`,
		`SELECT bundle_id='B' FROM runtime_bundle_refs WHERE owner_kind='binding'`,
		`SELECT bundle_id='A' FROM runtime_bundle_refs WHERE owner_kind='snapshot'`,
		`SELECT runtime_bundle_id='B' AND state='available' FROM volumes WHERE id='v'`,
		`SELECT local_generation_id='selfhost-system-root' FROM artifact_placements WHERE content_digest='image'`,
		`SELECT revision=4 AND name='kept' AND current_binding_id='b' AND template_id='template' FROM machines WHERE id='m'`,
		`SELECT settings_json='{"keep":42}' FROM meta`,
		`SELECT claimed_operation='@retired' FROM warm_pool_slots WHERE name='warm'`,
	} {
		var ok bool
		if err := f.db.ReadDB().QueryRowContext(ctx, q).Scan(&ok); err != nil || !ok {
			t.Fatalf("%s: %v, %v", q, ok, err)
		}
	}
	for _, q := range []string{`UPDATE runtime_instances SET runtime_bundle_id='A'`, `UPDATE runtime_bindings SET runtime_bundle_id='A'`, `UPDATE volumes SET runtime_bundle_id='A'`} {
		if _, err := f.db.DB().ExecContext(ctx, q); err == nil {
			t.Fatalf("missing SQL guard: %s", q)
		}
	}
}
