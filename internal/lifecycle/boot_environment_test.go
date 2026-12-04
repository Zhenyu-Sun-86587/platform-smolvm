package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type bootEnvironmentRuntime struct {
	systemLaunchRuntime
	launches []rt.LaunchSubmission
	attempts []rt.BootEnvironmentAttempt
	nonces   []string
	values   []string
}

func (f *bootEnvironmentRuntime) SubmitLaunchEnvironment(_ context.Context, launch rt.LaunchSubmission, attempt rt.BootEnvironmentAttempt, nonce string, values map[string]string) (rt.OperationReceipt, error) {
	f.launches = append(f.launches, launch)
	f.attempts = append(f.attempts, attempt)
	f.nonces = append(f.nonces, nonce)
	f.values = append(f.values, values["FIXTURE_KEY"])
	f.receipt = rt.OperationReceipt{OperationID: launch.OperationID, Kind: rt.Launch, RequestDigest: launch.RequestDigest,
		RouteID: "deep", InstanceID: launch.Expected.InstanceID, BundleDigest: f.route.BundleID,
		ExpectedExecutionEpoch: launch.Expected.ExecutionEpoch, Phase: "NEW", Decision: "NONE", Revision: 1}
	if len(f.launches) == 1 {
		return rt.OperationReceipt{}, rt.ErrUnavailable
	}
	f.receipt.Phase, f.receipt.Revision, f.receipt.Execution = "COMPLETED", 2, &f.execution
	f.receipt.BootEnvironment = &rt.BootEnvironmentProof{Revision: attempt.Revision, Execution: f.execution}
	return f.receipt, nil
}

func TestSystemBootEnvironmentReplaysFrozenAttemptAfterRotation(t *testing.T) {
	ctx := context.Background()
	official := &createRuntime{}
	engine, owner, epoch := runtimeTestEngine(t, ctx, official)
	engine.Config.StateDir = t.TempDir()
	engine.Config.Storage.MinBytes, engine.Config.Storage.MinPercent = 0, 0
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "system-bundle"}
	worker := &bootEnvironmentRuntime{}
	worker.route, worker.disposition = route, "RUNNING"
	worker.execution = rt.ExecutionRef{InstanceID: "worker-id", IncarnationID: "vmm-id", ExecutionEpoch: 1}
	engine.runtimes = rt.NewResolver(official, map[rt.BundleRoute]rt.Adapter{route: worker})
	if err := engine.DB.RegisterRuntime(ctx, route, "system-socket", json.RawMessage(`{"guest":{"boot_profiles":["system-debian-v1"]}}`)); err != nil {
		t.Fatal(err)
	}
	tpl := registry.Template{ID: "system", Name: "System", Version: 1, ImageDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Spec: json.RawMessage(`{"boot_mode":"system","root_generation_id":"debian-root"}`)}
	if err := engine.DB.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	store := environment.New(engine.DB, engine.Config.StateDir)
	store.OrganizationID = lifecycleFixtureOrganization(t, ctx, engine.DB, owner)
	change := func(revision, version int64, value string) {
		t.Helper()
		tx, err := engine.DB.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := store.Change(ctx, tx, revision, environment.Change{
			Reference: environment.Reference{Kind: environment.Secret, Scope: environment.Global, Name: "FIXTURE_KEY"},
			Action:    "set", Version: version, Value: value,
		}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	const first = "synthetic boot secret: quoted \" and \n multiline"
	change(1, 0, first)
	request := Create{Name: "boot-environment", TemplateID: tpl.ID, RuntimeInstanceID: route.InstanceID, BootMode: rt.BootSystem, Start: true}
	request.Resources.CPUs, request.Resources.Memory = 2, 1024
	accepted, _, err := engine.DB.Accept(ctx, registry.AcceptRequest{
		Kind: "create", OrganizationID: store.OrganizationID, Visibility: registry.MachineShared, PrincipalID: owner, Epoch: epoch, Key: "boot-environment", Scope: "POST /v1/machines", Name: request.Name,
		TemplateID: request.TemplateID, RuntimeInstanceID: route.InstanceID, Request: JSON(request), Heavy: true,
		AdmitRuntime: func(rt.BundleRoute, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.drive(ctx, accepted); err != nil {
		t.Fatal(err)
	}
	original, err := engine.DB.GetOperation(ctx, accepted.ID)
	if err != nil || original.State != registry.Observing || len(worker.launches) != 1 || worker.receipt.Phase != "NEW" {
		t.Fatalf("first submission was not recoverable: %s, %v", original.State, err)
	}
	spool := filepath.Join(engine.Config.StateDir, "secrets", "boot-environment-v1")
	files, err := os.ReadDir(spool)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one sealed delivery: %d, %v", len(files), err)
	}
	sealed, err := os.ReadFile(filepath.Join(spool, files[0].Name()))
	if err != nil || !bytes.HasPrefix(sealed, []byte("SAE1")) || bytes.Contains(sealed, []byte("synthetic boot secret")) ||
		bytes.Contains(original.Dispatch, []byte("synthetic boot secret")) || bytes.Contains(original.Dispatch, []byte(worker.nonces[0])) {
		t.Fatal("launch staging exposed sensitive material")
	}
	change(2, 2, "rotated synthetic boot secret")
	engine = New(engine.DB, engine.runtimes, engine.Config)
	if err = engine.drive(ctx, original); err != nil {
		t.Fatal(err)
	}
	settled, err := engine.DB.GetOperation(ctx, accepted.ID)
	if err != nil || settled.State != registry.Succeeded || len(worker.launches) != 2 || len(worker.requests) != 0 {
		t.Fatalf("retry failed to deliver the same accepted launch: %s, %v", settled.State, err)
	}
	if worker.attempts[0] != worker.attempts[1] || worker.nonces[0] != worker.nonces[1] || worker.values[0] != first || worker.values[1] != first ||
		!bytes.Equal(JSON(worker.launches[0]), JSON(worker.launches[1])) || !bytes.Contains(settled.Result, []byte(`"boot_environment_revision":{"catalog":2,"machine":1}`)) {
		t.Fatal("retry changed the protected launch material or lost its confirmed revision")
	}
	if files, err := os.ReadDir(spool); err != nil || len(files) != 0 {
		t.Fatal("the completed operation retained its short-lived material")
	}
}
