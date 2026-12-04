package platformapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

func TestMachineSpecCreateNormalizesIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
		invalid    bool
	}{
		{"outer", `{"isolated":true,"spec":{"version":1}}`, true, false},
		{"spec", `{"spec":{"version":1,"isolated":true}}`, true, false},
		{"both false", `{"isolated":false,"spec":{"version":1,"isolated":false}}`, false, false},
		{"conflict", `{"isolated":false,"spec":{"version":1,"isolated":true}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input machineSpecCreateRequest
			if err := json.Unmarshal([]byte(tc.body), &input); err != nil {
				t.Fatal(err)
			}
			var server Server
			spec, err := server.resolveMachineSpecCreate(auth.Principal{}, &input)
			if tc.invalid {
				if err == nil {
					t.Fatal("conflicting isolation inputs were accepted")
				}
				return
			}
			if err != nil || input.Isolated == nil || spec.Isolated == nil || *input.Isolated != tc.want || *spec.Isolated != tc.want {
				t.Fatal(input.Isolated, spec, err)
			}
		})
	}
}

func TestMachineSpecSeedKeepsDerivedIsolation(t *testing.T) {
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t", Name: "template", Version: 1, ImageDigest: "sha256:image"}); err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, tc := range []struct {
		id, parent, kind, request, captured string
	}{
		{"base", "", "create", `{"isolated":true}`, ""},
		{"fork", "base", "fork", `{"isolated":false}`, ""},
		{"restored", "", "restore", `{}`, `{"product_spec_capture":{"spec":{"version":1,"isolated":true}}}`},
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
			VALUES (?,?,'t',1,0,'stopped','{}','{}',0)`, tc.id, tc.id); err != nil {
			t.Fatal(err)
		}
		if err := registry.SeedMachineSpec(ctx, tx, tc.id, tc.parent, tc.id, tc.kind, json.RawMessage(tc.request), json.RawMessage(tc.captured), time.Now(), "", ""); err != nil {
			t.Fatal(err)
		}
		result, err := db.GetMachineSpecTx(ctx, tx, tc.id)
		if err != nil || result.Revision != 1 || result.Current.Isolated == nil || !*result.Current.Isolated {
			t.Fatalf("%s: %+v, %v", tc.id, result, err)
		}
	}
}
