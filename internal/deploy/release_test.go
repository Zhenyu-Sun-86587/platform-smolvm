package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestManagedReleasePlanStagingAndImmutableRevision(t *testing.T) {
	config := exampleConfig(t)
	pin, release := writeManagedRelease(t)
	config.Release = &pin
	config.LockTarget = "worker-a"
	config.WorkerSchema = release.WorkerSchema
	worker := &config.Targets[slices.IndexFunc(config.Targets, func(t Target) bool { return t.Role == Worker })]
	worker.Artifacts = nil
	worker.Units = nil
	for _, template := range releaseRoleUnits[Worker] {
		worker.Units = append(worker.Units, ManagedUnit{Name: roleUnitName(template, worker.Paths.Root)})
	}
	if got := roleUnitName("sandbox-worker@.service", "/opt/sandbox-platform"); got != `sandbox-worker@opt-sandbox\x2dplatform-.deploy\x2drole.env.service` {
		t.Fatalf("managed instance = %q", got)
	}
	worker.Bundle = &RuntimeBundle{Digest: release.RuntimeBundle.Digest, ReaderID: release.RuntimeBundle.ReaderID,
		Manifest: filepath.Join(worker.Paths.BundleHistory, strings.TrimPrefix(release.RuntimeBundle.Digest, "sha256:"), "runtime-bundle.json")}
	selection := Selection{TargetIDs: []string{worker.ID}}
	fresh := observer(func(_ Config, _ Target, item *Observation) {
		item.Install = InstallObservation{State: Missing}
		item.WorkerSchema = &SchemaObservation{State: Missing}
		item.Bundle.State = Missing
		for i := range item.Units {
			item.Units[i] = UnitObservation{Name: item.Units[i].Name, State: Missing, Activity: "inactive"}
		}
	})
	plan, err := BuildPlan(t.Context(), config, selection, fresh)
	if err != nil || !plan.Executable || len(plan.Targets) != 1 {
		t.Fatalf("staged release plan: %v, %+v", err, plan.Findings)
	}
	target := plan.Targets[0]
	if target.InstallAction != ActionCreate || target.WorkerSchema.Action != "initialize" || target.Restart != "start_units" {
		t.Fatalf("unexpected staged changes: %+v", target)
	}
	if err := ValidatePlanDigest(plan); err != nil {
		t.Fatal(err)
	}
	plan.Targets[0].Restart = "none"
	if err := ValidatePlanDigest(plan); err == nil {
		t.Fatal("changed restart plan passed digest validation")
	}

	installed := func(releaseDigest, workerBroker string) Observer {
		return observer(func(_ Config, t Target, item *Observation) {
			item.Install.Release = release.Version
			item.Install.ReleaseDigest = releaseDigest
			item.Install.ConfigDigest = t.ConfigDigest
			item.WorkerBroker = workerBroker
			for i := range item.Units {
				item.Units[i].Digest = release.unitDigest(t, item.Units[i].Name)
			}
		})
	}
	status, err := BuildStatus(t.Context(), config, selection, installed(pin.Digest, "ready"))
	if err != nil || !status.Ready || status.Targets[0].State != "current" || status.Targets[0].WorkerBroker != "ready" {
		t.Fatalf("current status: %v, %+v", err, status)
	}
	recovering, err := BuildStatus(t.Context(), config, selection, installed(pin.Digest, "recovering"))
	if err != nil || recovering.Ready || recovering.Targets[0].State != "worker_not_ready" ||
		recovering.Targets[0].WorkerBroker != "recovering" {
		t.Fatalf("recovering Worker status: %v, %+v", err, recovering)
	}
	readyPlan, err := BuildPlan(t.Context(), config, selection, installed(pin.Digest, "ready"))
	if err != nil || !readyPlan.Executable {
		t.Fatalf("ready Worker plan: %v, %+v", err, readyPlan.Findings)
	}
	recoveringPlan, err := BuildPlan(t.Context(), config, selection, installed(pin.Digest, "recovering"))
	if err != nil || recoveringPlan.Digest != readyPlan.Digest {
		t.Fatalf("broker status changed reviewed plan: %v, %q to %q", err, readyPlan.Digest, recoveringPlan.Digest)
	}
	plan, err = BuildPlan(t.Context(), config, selection, installed(otherDigest, "ready"))
	if err != nil || plan.Executable || !slices.ContainsFunc(plan.Findings, func(f Finding) bool { return f.Code == "install_revision_reused" }) {
		t.Fatalf("changed release revision: %v, %+v", err, plan.Findings)
	}

	if err := os.WriteFile(filepath.Join(filepath.Dir(pin.Path), "bin", "platformd"), []byte("wrong platformd"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err = BuildPlan(t.Context(), config, selection, fresh)
	if err != nil || plan.Executable || !slices.ContainsFunc(plan.Findings, func(f Finding) bool { return f.Code == "release_verification_failed" }) {
		t.Fatalf("changed release file: %v, %+v", err, plan.Findings)
	}
}

func TestWorkerVMIsolationUnitAndAdmissionFollowPinnedRelease(t *testing.T) {
	config := exampleConfig(t)
	worker := config.Targets[slices.IndexFunc(config.Targets, func(t Target) bool { return t.Role == Worker })]
	_, release := writeManagedRelease(t)
	ratio := 2.5
	worker.Worker.Admission = &WorkerAdmission{MemoryOversubRatio: &ratio}
	check := func(want string, expected bool) {
		t.Helper()
		findings := checkReleaseTarget(config, &release, worker)
		found := slices.ContainsFunc(findings, func(f Finding) bool {
			return f.Code == want && f.Subject == workerVMSlice
		})
		if found != expected {
			t.Fatalf("finding %s=%t, want %t: %+v", want, found, expected, findings)
		}
	}
	check("worker_admission_not_supported", true)
	release.Roles[Worker] = append(release.Roles[Worker], ReleaseUnitPath(workerVMSlice))
	check("worker_admission_not_supported", false)
	check("release_unit_instance_required", true)
	worker.Units = append(worker.Units, ManagedUnit{Name: workerVMSlice})
	check("release_unit_instance_required", false)
}

func writeManagedRelease(t *testing.T) (ReleasePin, ReleaseManifest) {
	t.Helper()
	root := t.TempDir()
	manifest := ReleaseManifest{
		Format: 2, Version: "2.1.0", Architecture: "amd64", RuntimeVersion: "1.37.2",
		PlatformSchema: 1046, WorkerSchema: 39, Roles: map[Role][]string{
			Control: {"bin/sandboxctl", "bin/platformd", "composio/bin/node", "composio/worker.mjs", "composio/connections.mjs",
				"composio/catalogue.mjs", "composio/package.json", "composio/package-lock.json", "composio/node_modules/@composio/core/package.json"},
			Worker: {"bin/sandboxctl", "bin/sandbox-node", "runtime/guest/agent", "runtime/guest/system-debian.tar.gz",
				"guest/bin/sandboxctl", "guest/bin/sandbox-git-credential", "guest/bin/sandbox-agent-session", "guest/bin/taskd",
				"guest/bin/taskctl", "guest/bin/task-runner", "guest/packages/automation.tgz", "guest/packages/client.tgz"},
			Proxy: {"bin/sandboxctl"},
		},
		SourceCommits: ReleaseCommits{strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40),
			strings.Repeat("d", 40), strings.Repeat("e", 40)},
	}
	for role, units := range releaseRoleUnits {
		for _, unit := range units {
			manifest.Roles[role] = append(manifest.Roles[role], "systemd/"+unit)
		}
	}
	files := map[string]string{}
	write := func(name string, data []byte) string {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(data))
		if files[name] == "" && name != "release-manifest.json" {
			files[name] = digest
			manifest.Files = append(manifest.Files, ReleaseFile{name, digest})
		}
		return digest
	}
	marshal := func(value any) []byte {
		bytes, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return bytes
	}
	for _, names := range manifest.Roles {
		for _, name := range names {
			write(name, []byte(name))
		}
	}
	write("install.sh", []byte("installer"))

	name := "runtime/metadata/managed-acceptance.json"
	write(name, marshal(map[string]string{"platformd_sha256": "sha256:" + files["bin/platformd"]}))
	manifest.Roles[Worker] = append(manifest.Roles[Worker], name, runtimeManifestPath)
	artifacts := []ReleaseFile{}
	for _, file := range manifest.Files {
		if strings.HasPrefix(file.Path, "runtime/") {
			artifacts = append(artifacts, ReleaseFile{strings.TrimPrefix(file.Path, "runtime/"), file.SHA256})
		}
	}
	reader := "runtime:managed:reader"
	sources := map[string]map[string]string{
		"smolvm": {"commit": manifest.SourceCommits.Runtime}, "libkrun": {"commit": manifest.SourceCommits.Libkrun},
		"libkrunfw": {"commit": manifest.SourceCommits.LibkrunFW},
	}
	bundle := map[string]any{"schema": "RuntimeBundle/1", "platform": "linux-x86_64", "sources": sources, "artifacts": artifacts,
		"contracts": map[string]string{"state_reader_id": reader}}
	bundleDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(marshal(bundle)))
	bundle["bundle_digest"] = bundleDigest
	write(runtimeManifestPath, marshal(bundle))
	manifest.RuntimeBundle = ReleaseBundle{runtimeManifestPath, bundleDigest, reader}
	releaseDigest := "sha256:" + write("release-manifest.json", marshal(manifest))
	pin := ReleasePin{filepath.Join(root, "release-manifest.json"), releaseDigest}
	if _, err := verifyRelease(context.Background(), pin.Path, pin.Digest); err != nil {
		t.Fatal(err)
	}
	return pin, manifest
}
