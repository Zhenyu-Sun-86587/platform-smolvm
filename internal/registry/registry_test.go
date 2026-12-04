package registry_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

func TestAcceptedCreateSurvivesLostResponse(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "platform.db")
	s, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := auth.New(s).Bootstrap(ctx, "owner", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	err = s.EnsureTemplate(ctx, registry.Template{ID: "t1", Name: "managed", Version: 1, ImageDigest: "alpine@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := s.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	org, err := s.CurrentOrganization(ctx, p.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	req := registry.AcceptRequest{OrganizationID: org.ID, PrincipalID: p.ID, PrincipalScope: []byte(`{"access":"manage"}`), Kind: "create", Name: "example", TemplateID: "t1", Key: "lost-response", Epoch: ctl.ControlEpoch, Scope: "POST /v1/machines", Heavy: true, Request: []byte(`{"name":"example"}`)}
	req.ResolveCreateDefaults = func(context.Context, *sql.Tx) (json.RawMessage, json.RawMessage, error) {
		return []byte(`{"name":"example","network":{"network_id":"test","mode":"native"}}`), []byte(`{"enabled":true,"timeout_seconds":1800}`), nil
	}
	op, again, err := s.Accept(ctx, req)
	if err != nil || again {
		t.Fatal(again, err)
	}
	if _, err := registry.Open(ctx, path); !errors.Is(err, registry.ErrLocked) {
		t.Fatalf("second writer: %v", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	req.ResolveCreateDefaults = func(context.Context, *sql.Tx) (json.RawMessage, json.RawMessage, error) {
		t.Fatal("idempotent replay consulted new operator defaults")
		return nil, nil, registry.ErrInvalid
	}
	replay, again, err := s.Accept(ctx, req)
	if err != nil || !again || op.ID != replay.ID || op.RuntimeName != replay.RuntimeName {
		t.Fatal(replay, again, err)
	}
	originalMachine, err := s.GetMachine(ctx, op.MachineID)
	if err != nil || string(originalMachine.IdlePolicy) != `{"enabled":true,"timeout_seconds":1800}` {
		t.Fatal(string(originalMachine.IdlePolicy), err)
	}
	const expected = `{"name":"example","network":{"network_id":"test","mode":"native"}}`
	if string(originalMachine.Spec) != expected || string(replay.Request) != expected {
		t.Fatal(string(originalMachine.Spec), string(replay.Request))
	}
	if _, err = json.Marshal(replay); err != nil {
		t.Fatal(err)
	}
	req.Name = "other"
	if _, _, err = s.Accept(ctx, req); !errors.Is(err, registry.ErrIdempotency) {
		t.Fatal(err)
	}
	ms, err := s.ListMachines(ctx)
	if err != nil || len(ms) != 1 {
		t.Fatalf("machines=%d err=%v", len(ms), err)
	}
}

func TestStartRejectsStandbyBeforeCreatingOperation(t *testing.T) {
	ctx := t.Context()
	store, err := registry.Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	owner, err := auth.New(store).Bootstrap(ctx, "owner", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureTemplate(ctx, registry.Template{
		ID: "standby-template", Name: "standby", Version: 1, ImageDigest: "sha256:fixture",
	}); err != nil {
		t.Fatal(err)
	}
	control, err := store.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		  VALUES('standby-machine','standby','standby-template',1,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,power_state)
		  VALUES('standby-binding','standby-machine',1,'runtime-standby','current','standby-tasks','test-spec','standby');
		UPDATE machines SET current_binding_id='standby-binding' WHERE id='standby-machine'
	`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Accept(ctx, registry.AcceptRequest{
		PrincipalID: owner.ID, PrincipalScope: []byte(`{"access":"manage"}`),
		Kind: "start", MachineID: "standby-machine", Epoch: control.ControlEpoch,
		Key: "bad-start", Scope: "POST /v1/machines/standby-machine/start",
	}); !errors.Is(err, registry.ErrPowerState) {
		t.Fatalf("start with standby binding: %v", err)
	}
	var count int
	if err := store.DB().QueryRowContext(ctx, "SELECT count(*) FROM operations").Scan(&count); err != nil || count != 0 {
		t.Fatalf("rejected start created an operation: count=%d, %v", count, err)
	}
}

func TestDeletedMachineNameInOperationHistory(t *testing.T) {
	ctx := t.Context()
	store, err := registry.Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.EnsureTemplate(ctx, registry.Template{
		ID: "t_history", Name: "history", Version: 1, ImageDigest: "sha256:fixture",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running,deleted_at)
		  VALUES('m_deleted','brisk-brook','t_history',2,1,'deleted','{}','{}',0,10);
		INSERT INTO operations(id,control_epoch,machine_id,binding_generation,kind,state,stage,request_json,effect,created_at,updated_at,heavy)
		  VALUES('op_delete','epoch','m_deleted',1,'delete','succeeded','completed','{}','applied',1,10,0);
	`); err != nil {
		t.Fatal(err)
	}
	if operations, err := store.ListOperations(ctx, "", func(item registry.Operation) bool { return item.MachineID == "m_deleted" }); err != nil || len(operations) != 1 || operations[0].MachineName != "brisk-brook" {
		t.Fatalf("operation history = %+v, %v", operations, err)
	}
	if operation, err := store.GetOperation(ctx, "op_delete"); err != nil || operation.MachineName != "brisk-brook" {
		t.Fatalf("operation = %+v, %v", operation, err)
	}
}
