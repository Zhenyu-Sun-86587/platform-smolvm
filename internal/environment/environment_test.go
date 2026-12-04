package environment

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-platform/internal/registry"
)

func TestResolveEnvironmentAfterRotationForkAndScopeMove(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := registry.Open(ctx, filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var registered bool
	if err = db.ReadDB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='environment_catalog')").Scan(&registered); err != nil {
		t.Fatal(err)
	}
	if !registered {
		ddl, err := os.ReadFile(filepath.Join("..", "..", "migrations", "pending", "m03_environment.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().ExecContext(ctx, string(ddl)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.DB().ExecContext(ctx, `
		INSERT INTO principals(id,username,created_at) VALUES('owner','owner',0);
		INSERT INTO organizations(id,name,created_at) VALUES('primary','Primary',0),('secondary','Secondary',0);
		INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('template','fixture',1,'x','{}','{}');
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('source','source','template',1,0,'stopped','{}','{}',0);
		INSERT INTO machine_ownership VALUES('source','primary','owner','shared')`); err != nil {
		t.Fatal(err)
	}
	store := New(db, dir)
	store.OrganizationID = "primary"
	change := func(revision int64, in Change, want error) ChangeResult {
		t.Helper()
		tx, err := db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		out, err := store.Change(ctx, tx, revision, in)
		if !errors.Is(err, want) {
			t.Fatalf("catalog mutation error = %v, want %v", err, want)
		}
		if want == nil {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	configure := func(machine string, revision int64, config Configuration, want error) MachineView {
		t.Helper()
		tx, err := db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := store.AuthorizeBindings(ctx, tx, machine, config); err != nil {
			t.Fatal(err)
		}
		out, err := store.Configure(ctx, tx, machine, revision, config)
		if !errors.Is(err, want) {
			t.Fatalf("machine configuration error = %v, want %v", err, want)
		}
		if want == nil {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	secret := Reference{Kind: Secret, Scope: Unattached, Name: "CONNECT_KEY"}
	plain := Reference{Kind: Env, Scope: Global, Name: "COLOR"}
	change(1, Change{Reference: plain, Action: "set", Value: "blue"}, nil)
	change(2, Change{Reference: Reference{Kind: Secret, Scope: Global, Name: plain.Name}, Action: "set", Value: "no"}, registry.ErrConflict)
	first := change(2, Change{Reference: secret, Action: "set", Value: "sealed-initial"}, nil)
	config := Configuration{Env: map[string]string{"COLOR": "green"}, Bindings: map[string]Reference{"TOKEN": secret}}
	view := configure("source", 1, config, nil)
	configure("source", 1, config, registry.ErrRevision)
	if view.Revision != (Revision{Catalog: 3, Machine: 2}) {
		t.Fatalf("incorrect independent revisions: %#v", view.Revision)
	}
	before, err := store.Resolve(ctx, "source", map[string]string{"COLOR": "red", "HOME": "/fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if before.Values["COLOR"] != "red" || before.Values["HOME"] != "/fixture" || before.Values["TOKEN"] != "sealed-initial" {
		t.Fatal("initial precedence or secret binding was incorrect")
	}
	for _, key := range []string{"SANDBOX_GUEST_ID", "SANDBOX_GIT_RELAY_SOCKET", "SANDBOX_GIT_RELAY_TOKEN_FILE"} {
		if _, err = store.Resolve(ctx, "source", map[string]string{key: "override"}); !errors.Is(err, ErrReserved) {
			t.Fatal("protected bridge override was accepted")
		}
	}
	childSpec := "INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running) " +
		"SELECT 'fork','fork',template_id,1,0,'stopped',spec_json,idle_policy_json,keep_running FROM machines WHERE id='source'; INSERT INTO machine_ownership VALUES('fork','primary','owner','private')"
	if _, err := db.DB().ExecContext(ctx, childSpec); err != nil {
		t.Fatal(err)
	}
	old := exec.Command("/bin/sh", "-c", "read -r _; printf '%s' \"$TOKEN\"")
	old.Env = []string{"TOKEN=" + before.Values["TOKEN"]}
	oldInput, err := old.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOutput, err := old.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = old.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Process.Kill() })
	rotated := change(3, Change{Reference: secret, Action: "set", Value: "sealed-replacement", Version: first.Version}, nil)
	if changed, err := store.Resolve(ctx, "source", nil); err != nil || changed.Values["TOKEN"] != "sealed-replacement" {
		t.Fatal("authorized machine failed to resolve the latest version", err)
	}
	foreign := New(db, dir)
	foreign.OrganizationID = "secondary"
	if other, err := foreign.Catalog(ctx); err != nil || len(other.Items) != 0 || other.Revision != 1 {
		t.Fatal("foreign organization received catalog data", other, err)
	}
	if rotated.Version <= first.Version {
		t.Fatal("rotation did not advance the version")
	}
	after, err := store.Resolve(ctx, "fork", nil)
	if err != nil {
		t.Fatal(err)
	}
	if after.Values["TOKEN"] != "" || after.Values["COLOR"] != "green" || after.Revision.Catalog <= before.Revision.Catalog {
		t.Fatal("fork gained a machine-bound secret or lost its own literal")
	}
	if _, err = oldInput.Write([]byte("now\n")); err != nil {
		t.Fatal(err)
	}
	_ = oldInput.Close()
	oldBytes, err := io.ReadAll(oldOutput)
	if err != nil {
		t.Fatal(err)
	}
	if err = old.Wait(); err != nil || string(oldBytes) != "sealed-initial" {
		t.Fatal("the old process lost its original environment")
	}
	for _, value := range []any{view, before, after} {
		raw, err := json.Marshal(value)
		if err != nil || strings.Contains(string(raw), "sealed-initial") || strings.Contains(string(raw), "sealed-replacement") {
			t.Fatal("public metadata serialized a sealed value")
		}
	}
	catalog, err := store.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(catalog); strings.Contains(string(raw), "sealed-replacement") {
		t.Fatal("catalog serialized a sealed value")
	}
	moved := change(4, Change{Reference: secret, Action: "move", Target: Global}, nil)
	if moved.Updated != 2 || moved.Version != rotated.Version {
		t.Fatal("scope move did not preserve both active machine references")
	}
	secret.Scope = Global
	change(5, Change{Reference: secret, Action: "remove"}, nil)
	if removed, err := store.Resolve(ctx, "source", nil); err != nil || removed.Values["TOKEN"] != "" {
		t.Fatal("removed binding continued injecting a value", err)
	}
	resolved, err := store.Resolve(ctx, "fork", map[string]string{"TOKEN": "per-launch"})
	if err != nil || resolved.Values["TOKEN"] != "per-launch" {
		t.Fatal("final override did not replace the removed binding")
	}
	recreated := change(6, Change{Reference: secret, Action: "set", Value: "sealed-recreated"}, nil)
	if recreated.Version <= rotated.Version {
		t.Fatal("recreated reference reused an old version")
	}
}
