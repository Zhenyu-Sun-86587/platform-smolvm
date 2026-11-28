package registry_test

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

func TestM01MigrationPreservesExistingCredentialsAndGuestReceipt(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "platform.db")
	old := legacyRegistry(t, path, 1025)
	t.Cleanup(func() { _ = old.Close() })
	const ownerToken = "fixture-owner-api-token"
	guestToken := "sbg_" + strings.Repeat("a", 43)
	expires := time.Now().Add(time.Hour).UnixMilli()
	if _, err := old.Exec(`
		INSERT INTO meta(id,schema_version,installation_id,control_epoch) VALUES(1,1025,'install','control');
		INSERT INTO principals(id,username,created_at) VALUES('owner','owner',1),('guest','guest',1);
		INSERT INTO installation_owner(singleton,principal_id) VALUES(1,'owner');
		INSERT INTO credentials(id,principal_id,kind,digest,scope_json,created_at)
		VALUES('owner-token','owner','api_token',?,'{"access":"manage"}',1);
		INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('tpl','base',1,'image','{}','{}');
		INSERT INTO runtime_bundles VALUES('bundle','bundle','{}','verified','active',1);
		INSERT INTO runtime_instances(id,lane,runtime_bundle_id,endpoint_key,status,revision,local_instance_id,worker_endpoint_key)
		VALUES('serve','deep','bundle','worker/local-worker/runtime/serve','registered',1,'serve','/run/example.sock');
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m_source','source','tpl',1,7,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,
			runtime_instance_id,runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state)
		VALUES('binding','m_source',7,'source','current','tasks','spec','serve','bundle','vm','inc',8,'running');
		UPDATE machines SET current_binding_id='binding' WHERE id='m_source';
		INSERT INTO guest_identities VALUES('m_source','guest','owner');
		INSERT INTO guest_grants(id,source_machine_id,action,expires_at,revision,maximum_uses,used_count)
		VALUES('grant','m_source','machine.create',?,3,2,1);
		INSERT INTO guest_credentials VALUES('guest-token',?,'grant','binding','serve','bundle','vm','inc',8,?);
		INSERT INTO operations(id,control_epoch,principal_id,machine_id,binding_id,binding_generation,runtime_name,
			kind,state,stage,request_json,effect,created_at,updated_at,heavy,runtime_instance_id,runtime_bundle_id)
		VALUES('op','control','guest','m_source','binding',7,'source','create','succeeded','done','{}','applied',1,2,0,'serve','bundle');
		INSERT INTO guest_operation_authority VALUES('op','guest-token','grant',3);
		INSERT INTO guest_call_leases VALUES('lease','grant',?);
		INSERT INTO guest_proxy_rate VALUES('grant',1,1)`, fmt.Sprintf("%x", sha256.Sum256([]byte(ownerToken))), expires,
		fmt.Sprintf("%x", sha256.Sum256([]byte(guestToken))), expires, expires); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service := auth.New(store)
	if owner, err := service.Authenticate(ctx, ownerToken); err != nil || owner.ID != "owner" || owner.DeviceID != "" {
		t.Fatal(owner, err)
	}
	peer := auth.AttestedGuestContext{MachineID: "m_source", BindingID: "binding", WorkerID: registry.LocalWorkerID,
		RuntimeInstanceID: "serve", RuntimeBundleID: "bundle", RuntimeObjectID: "vm", IncarnationID: "inc",
		Generation: 7, ExecutionEpoch: 8}
	guest, err := service.AuthenticateGuest(ctx, peer, guestToken, auth.GuestCreate, "")
	if err != nil || guest.ID != "guest" || guest.Automatic || guest.Revision != 3 {
		t.Fatal(guest, err)
	}
	if err := store.CheckGuestDispatch(ctx, "op"); err != nil {
		t.Fatal(err)
	}
	if op, err := store.GuestOperation(ctx, "op", guest.ID, guest.GrantID); err != nil || op.State != "succeeded" || op.Effect != "applied" {
		t.Fatal(op, err)
	}
	var used, leases, rates int
	err = store.ReadDB().QueryRowContext(ctx, `SELECT used_count,
		(SELECT COUNT(*) FROM guest_call_leases WHERE grant_id='grant'),
		(SELECT uses FROM guest_proxy_rate WHERE grant_id='grant') FROM guest_grants WHERE id='grant'`).Scan(&used, &leases, &rates)
	if err != nil || used != 1 || leases != 1 || rates != 1 {
		t.Fatal(used, leases, rates, err)
	}
}
