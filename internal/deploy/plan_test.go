package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	otherDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	oldDigest   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func exampleConfig(t *testing.T) Config {
	t.Helper()
	config, err := Load("../../packaging/install/deploy.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func observed(config Config, target Target) Observation {
	result := Observation{
		Install: InstallObservation{State: Present, Revision: config.InstallRevision},
		Lock:    LockObservation{State: Missing, Path: target.Paths.Lock}, ReaderHistory: Present,
		ReaderReferencesState: Present,
	}
	for _, spec := range managedPaths(target) {
		result.Paths = append(result.Paths, PathObservation{State: Present, Path: spec.path, Digest: spec.digest})
	}
	for _, unit := range target.Units {
		result.Units = append(result.Units, UnitObservation{State: Present, Name: unit.Name, Activity: "active", Digest: unit.Digest})
	}
	if target.Bundle != nil {
		result.Bundle = BundleObservation{State: Present, Path: target.Bundle.Manifest, Digest: target.Bundle.Digest, ReaderID: target.Bundle.ReaderID}
		result.Install.BundleDigest, result.Install.ReaderID = target.Bundle.Digest, target.Bundle.ReaderID
	}
	switch target.Role {
	case Control:
		result.PlatformSchema = &SchemaObservation{State: Present, Version: config.PlatformSchema}
	case Worker:
		result.WorkerSchema = &SchemaObservation{State: Present, Version: config.WorkerSchema}
		result.WorkerActivity = "idle"
	}
	for _, c := range expectedCapabilities(target) {
		c.State = Present
		result.Capabilities = append(result.Capabilities, c)
	}
	return result
}

func observer(changes func(Config, Target, *Observation)) Observer {
	return ObserverFunc(func(_ context.Context, config Config, target Target) (Observation, error) {
		item := observed(config, target)
		if changes != nil {
			changes(config, target, &item)
		}
		return item, nil
	})
}

func TestManagedPlanSelectionAndDigests(t *testing.T) {
	ctx := context.Background()
	config := exampleConfig(t)
	base, err := BuildPlan(ctx, config, Selection{}, observer(nil))
	if err != nil || !base.Executable || len(base.Targets) != 3 {
		t.Fatalf("base plan %v %+v", err, base.Findings)
	}
	for _, target := range base.Targets {
		if target.InstallAction != ActionUnchanged || target.Restart != "none" {
			t.Fatalf("unexpected changes: %+v", target)
		}
	}
	slices.Reverse(config.Targets)
	reordered, err := BuildPlan(ctx, config, Selection{}, observer(func(_ Config, _ Target, item *Observation) {
		slices.Reverse(item.Paths)
		slices.Reverse(item.Capabilities)
		item.Recorded = json.RawMessage(`{"source":"recorded"}`)
	}))
	if err != nil || base.Digest != reordered.Digest || base.EvidenceDigest != reordered.EvidenceDigest {
		t.Fatalf("reordered plan: %q != %q (%v)", base.Digest, reordered.Digest, err)
	}
	for i := range config.Targets {
		if config.Targets[i].Role == Proxy {
			config.Targets[i].ConfigDigest = otherDigest
		}
	}
	changed, err := BuildPlan(ctx, config, Selection{}, observer(nil))
	if err != nil || changed.ConfigDigest == base.ConfigDigest || changed.Digest == base.Digest {
		t.Fatalf("config pin change not recorded: %+v (%v)", changed, err)
	}
	selection := Selection{TargetIDs: []string{"worker-a", "proxy-a"}, Roles: []Role{Worker}}
	selected, err := BuildInventory(ctx, config, selection, observer(nil))
	if err != nil || !selected.Complete || len(selected.Targets) != 1 ||
		selected.Targets[0].Desired.ID != "worker-a" || selected.ClusterLock.TargetID != "control-a" {
		t.Fatalf("unexpected selection and cluster lock: %+v (%v)", selected, err)
	}
	_, err = BuildPlan(ctx, config, Selection{TargetIDs: []string{"proxy-a"}, Roles: []Role{Worker}}, nil)
	var input InputError
	if !errors.As(err, &input) {
		t.Fatalf("empty intersection error = %v", err)
	}
}

func TestPlannerFindingsAndIndependentSchemas(t *testing.T) {
	config := exampleConfig(t)
	for i := range config.Targets {
		if config.Targets[i].Role == Worker {
			config.Targets[i].Worker.NetworkNamespace = "/run/netns/worker-a"
			config.Targets[i].Worker.OverlayConfig = "/etc/sandbox-node/overlay.json"
			config.Targets[i].ManagedRouteDomains[0].Enabled = true
		}
	}
	plan, err := BuildPlan(context.Background(), config, Selection{}, observer(func(_ Config, target Target, item *Observation) {
		switch target.Role {
		case Control:
			item.Lock.State, item.Lock.Held = Present, true
			item.PlatformSchema.Version--
			item.Units[0].Activity = "transitioning"
		case Worker:
			item.WorkerSchema.Version--
			item.WorkerActivity = "active"
			for i := range item.Capabilities {
				switch item.Capabilities[i].ID {
				case "kvm":
					item.Capabilities[i].State = Missing
				case "wireguard-config":
					item.Capabilities[i].State = Mismatch
				}
			}
		case Proxy:
			item.Paths[1].State, item.Paths[1].Detail = Unknown, "permission denied"
		}
	}))
	if err != nil || plan.Executable {
		t.Fatalf("blocked plan expected: %+v (%v)", plan, err)
	}
	for _, want := range []struct{ code, target, subject string }{
		{"cluster_install_lock_held", "control-a", config.Targets[0].Paths.Lock},
		{"systemd_activity_transitioning", "control-a", "platformd-deep.service"},
		{"configuration_unknown", "proxy-a", config.Targets[1].Paths.Config},
		{"capability_missing", "worker-a", "kvm"},
		{"capability_mismatch", "worker-a", "wireguard-config/replace-with-configured-route-domain"},
		{"worker_drain_or_downtime_required", "worker-a", ""},
	} {
		if !slices.ContainsFunc(plan.Findings, func(f Finding) bool {
			return f.Code == want.code && f.TargetID == want.target && f.Subject == want.subject
		}) {
			t.Errorf("missing finding %+v in %+v", want, plan.Findings)
		}
	}
	control, worker := plan.Targets[0], plan.Targets[2]
	if control.PlatformSchema == nil || !control.PlatformSchema.BackupRequired || control.WorkerSchema != nil ||
		worker.WorkerSchema == nil || !worker.WorkerSchema.BackupRequired || worker.PlatformSchema != nil ||
		control.PlatformSchema.Desired == worker.WorkerSchema.Desired {
		t.Fatalf("independent migrations missing: control=%+v worker=%+v", control, worker)
	}
}

func TestPlannerRetainsExactReadersAndHonorsRegistryPolicy(t *testing.T) {
	ctx := context.Background()
	config := exampleConfig(t)
	observe := func(restricted bool) Observer {
		return observer(func(_ Config, target Target, item *Observation) {
			switch target.Role {
			case Control:
				item.ReaderReferences = []ReaderReference{
					{Kind: "statepoint", ID: "restore-point", BundleDigest: oldDigest, ReaderID: "legacy-reader"},
				}
				if restricted {
					item.Readers = []ReaderObservation{
						{BundleObservation: BundleObservation{State: Missing, Digest: oldDigest}, Security: "quarantined"},
					}
				}
			case Worker:
				item.Readers = []ReaderObservation{
					{BundleObservation: BundleObservation{State: Present, Path: "/opt/sandbox-platform/runtime-bundles/legacy/runtime-bundle.json",
						Digest: oldDigest, ReaderID: "legacy-reader"}, Security: "unregistered"},
				}
			}
		})
	}
	plan, err := BuildPlan(ctx, config, Selection{}, observe(false))
	if err != nil || !plan.Executable || len(plan.Targets[0].RetainReaders) != 1 {
		t.Fatalf("reader retention plan: %+v (%v)", plan.Findings, err)
	}
	reader := plan.Targets[0].RetainReaders[0]
	if reader.State != "retain" || reader.ReaderTargetID != "worker-a" || reader.ReaderPath == "" {
		t.Fatalf("incorrect reader retained: %+v", reader)
	}
	for _, test := range []struct {
		selection  Selection
		restricted bool
		state      string
	}{
		{selection: Selection{Roles: []Role{Control}}, state: "missing"},
		{restricted: true, state: "restricted"},
	} {
		plan, err := BuildPlan(ctx, config, test.selection, observe(test.restricted))
		if err != nil || plan.Executable || plan.Targets[0].RetainReaders[0].State != test.state {
			t.Fatalf("missing or restricted reader not blocking: %+v (%v)", plan, err)
		}
	}
}

func TestPlannerConfigChangeAndUnmanagedFiles(t *testing.T) {
	ctx := context.Background()
	config := exampleConfig(t)
	find := func(state string) Observer {
		return observer(func(_ Config, target Target, item *Observation) {
			if target.Role == Proxy {
				item.Install.State = state
				item.Paths[1].Digest = otherDigest
			}
		})
	}
	for _, test := range []struct {
		state, action, restart string
		executable             bool
	}{
		{Present, ActionUpdate, "required", true},
		{Missing, ActionBlocked, "start_units", false},
	} {
		plan, err := BuildPlan(ctx, config, Selection{Roles: []Role{Proxy}}, find(test.state))
		if err != nil || plan.Executable != test.executable {
			t.Fatalf("%s state plan findings: %+v (%v)", test.state, plan.Findings, err)
		}
		target := plan.Targets[0]
		if target.Changes[1].Action != test.action || target.Restart != test.restart {
			t.Fatalf("%s state change: %+v", test.state, target)
		}
	}
}

func TestDeploymentConfigRejectsInlineSecrets(t *testing.T) {
	example, err := os.ReadFile("../../packaging/install/deploy.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	original := string(example)
	for _, test := range []struct{ name, old, new string }{
		{"inline credential", "credential_ref: env:REPLACE_WITH_DNS_CREDENTIAL", "credential_ref: plaintext-secret"},
		{"unknown key", "credential_ref: env:REPLACE_WITH_DNS_CREDENTIAL", "password: plaintext-secret"},
		{"invalid disk identity", "by-id:wwn-replace-with-disk-wwn", "wwn:replace-with-disk-wwn"},
		{"noncanonical DB", "/var/lib/smolvm-deep/worker/catalog.sqlite", "/var/lib/smolvm-deep/worker/../catalog.sqlite"},
		{"overlay without explicit files", "enabled: false", "enabled: true"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := strings.Replace(original, test.old, test.new, 1)
			if config == original {
				t.Fatalf("fixture replacement %q was not found", test.old)
			}
			filename := filepath.Join(t.TempDir(), "deploy.yaml")
			if err := os.WriteFile(filename, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(filename)
			if err == nil || strings.Contains(err.Error(), "plaintext-secret") {
				t.Fatalf("validation returned unsafe or absent error: %v", err)
			}
		})
	}
}
