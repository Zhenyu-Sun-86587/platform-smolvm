package registry

import (
	"path/filepath"
	"testing"

	rt "sandbox-platform/internal/runtime"
)

func TestDefaultHTTPSManualUpstreamSurvivesFork(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.EnsureTemplate(ctx, Template{ID: "t", Name: "fixture", Version: 1, ImageDigest: "fixture-image"}); err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, id := range []string{"source", "child", "batch-child"} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO machines
			(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
			VALUES (?,?,'t',1,0,'stopped','{}','{}',0)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO machine_ingress
		(machine_id,revision,https_mode,https_port,https_protocol,ssh_enabled,ssh_revision,bot_protection,https_public)
		VALUES ('source',7,'manual',18443,'https',0,5,'off',0)`); err != nil {
		t.Fatal(err)
	}
	want := DefaultHTTPSPolicy{Mode: "manual", Port: 18443, Protocol: "https", BotProtection: "off"}
	for _, target := range []struct{ id, kind string }{{"child", rt.IndependentFork}, {"batch-child", rt.ForkBatch}} {
		if err := seedDefaultHTTPS(ctx, tx, target.id, "source", target.kind, nil); err != nil {
			t.Fatal(err)
		}
		policy, err := readDefaultHTTPSPolicy(ctx, tx, target.id)
		if err != nil || policy != want {
			t.Fatalf("Fork %s policy = %+v, %v", target.kind, policy, err)
		}
		var sshEnabled bool
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT ssh_enabled,ssh_revision FROM machine_ingress WHERE machine_id=?`,
			target.id).Scan(&sshEnabled, &revision); err != nil || !sshEnabled || revision != 1 {
			t.Fatalf("Fork %s SSH settings = %v, %d, %v", target.kind, sshEnabled, revision, err)
		}
	}
	source, err := readDefaultHTTPSPolicy(ctx, tx, "source")
	if err != nil || source != want {
		t.Fatalf("source policy = %+v, %v", source, err)
	}
}
