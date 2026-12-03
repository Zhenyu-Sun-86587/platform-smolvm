package platformapi

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/servicehealth"
)

func TestSystemCreateTemplateDiskCapacity(t *testing.T) {
	s, db, _, token := newTestAPIServer(t)
	ctx := t.Context()
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.Config.API.PublicOrigin = "https://sandbox.test"
	f := m12StorageFixture{Server: s, t: t, epoch: control.ControlEpoch}
	digest := "sha256:" + strings.Repeat("1", 64)
	for _, tpl := range []registry.Template{
		{ID: "system", Name: "System", Version: 1, ImageDigest: digest, Spec: json.RawMessage(`{"boot_mode":"system","root_generation_id":"root"}`)},
		{ID: "oci", Name: "OCI", Version: 1, ImageDigest: digest},
	} {
		if err := db.EnsureTemplate(ctx, tpl); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want uint64) {
		t.Helper()
		var page struct {
			Items []struct {
				ID   string  `json:"template_id"`
				Size *uint64 `json:"root_disk_bytes"`
			} `json:"items"`
		}
		f.request("GET", "/v1/templates", "", "", token, 0, 200, &page)
		if len(page.Items) != 2 {
			t.Fatalf("templates: %+v", page.Items)
		}
		for _, item := range page.Items {
			if item.ID == "system" && want > 0 {
				if item.Size == nil || *item.Size != want {
					t.Fatalf("missing or incorrect System root capacity: %+v, want %d", item, want)
				}
			} else if item.Size != nil {
				t.Fatalf("unexpected root size for %s: %d", item.ID, *item.Size)
			}
		}
	}
	check(0)
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	if err := db.RegisterRuntime(ctx, route, "/run/serve.sock", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	const size = 1536 << 20
	if err := db.RecordArtifactPlacement(ctx, registry.LocalWorkerID, route.InstanceID, route.BundleID, digest, "root", size); err != nil {
		t.Fatal(err)
	}
	check(size)
	response := f.request("POST", "/v1/machines", `{"name":"larger","template_id":"system","runtime_instance_id":"serve","resources":{"storage_gib":10}}`, "larger", token, 0, 400, nil)
	if !strings.Contains(response.Body.String(), "root disk capacity is determined by its template") {
		t.Fatalf("unexpected refusal: %s", response.Body.String())
	}
}

func TestSystemMachineProjectsObservedCapacityAndHealth(t *testing.T) {
	s, _ := managedSSHTunnelFixture(t)
	ctx := t.Context()
	m, err := s.DB.GetMachine(ctx, "m_managed_ssh")
	if err != nil {
		t.Fatal(err)
	}
	b := m.CurrentBinding
	now := time.Now().UTC()
	m.Spec = json.RawMessage(`{"resources":{"cpu_count":2,"memory_mib":1536,"balloon_target_mib":512}}`)
	m.ObservedAt = &now
	b.PowerState = registry.PowerRunning
	health := map[string]any{"task_execution": b.ExecutionRef(), "task_metadata_status": "complete",
		"managed_task_activity": "tasks_running", "root_disk_bytes": uint64(3 << 30), "network_identity": "published"}
	view := func() machineView {
		t.Helper()
		b.Health = lifecycle.JSON(health)
		v, err := s.viewMachine(ctx, m, false)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	result := view()
	var resources map[string]uint64
	if err := json.Unmarshal(result.Resources, &resources); err != nil {
		t.Fatal(err)
	}
	if resources["storage_gib"] != 3 || resources["balloon_target_mib"] != 512 || resources["memory_mib"] != 1536 || result.RootDiskBytes != 3<<30 {
		t.Fatalf("resources %s, root %d", result.Resources, result.RootDiskBytes)
	}
	if result.Health.Workload != "tasks_running" || result.Health.Services != "no_enabled_services" || result.Health.NetworkIdentity != "published" {
		t.Fatalf("health %+v", result.Health)
	}
	_, err = s.DB.DB().ExecContext(ctx, `INSERT INTO services(id,machine_id,name,revision,kind,guest_port,readiness_json,access_json,enabled)
		VALUES ('svc',?,'http',1,'http',8080,'{}','{}',1)`, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if h := view().Health; h.Services != "unknown" {
		t.Fatalf("unobserved service looked healthy: %+v", h)
	}
	key := serviceObservationIdentity(service{Revision: 1}, b)
	s.serviceHealth.Record("svc", key, servicehealth.Diagnose(servicehealth.StageWorkerUpstream, nil))
	if h := view().Health; h.Services != "ready" {
		t.Fatalf("current upstream observation missing: %+v", h)
	}
	health["workload"] = "failed"
	if h := view().Health; h.Workload != "failed" {
		t.Fatalf("task activity hid workload failure: %+v", h)
	}
	delete(health, "workload")
	b.ExecutionEpoch++
	if h := view().Health; h.Workload != "unknown" || h.Services != "stale" {
		t.Fatalf("previous execution's evidence leaked: %+v", h)
	}
	// A machine that predates disk observations can use the verified image size.
	delete(health, "root_disk_bytes")
	const imageSize = 1536 << 20
	if err := s.DB.RecordArtifactPlacement(ctx, registry.LocalWorkerID, b.RuntimeInstanceID, b.RuntimeBundleID,
		"sha256:"+strings.Repeat("1", 64), "root", imageSize); err != nil {
		t.Fatal(err)
	}
	result = view()
	var observed struct {
		StorageGiB float64 `json:"storage_gib"`
	}
	if err := json.Unmarshal(result.Resources, &observed); err != nil {
		t.Fatal(err)
	}
	if result.RootDiskBytes != imageSize || observed.StorageGiB != 1.5 {
		t.Fatalf("fractional root misreported: %d bytes, %s", result.RootDiskBytes, result.Resources)
	}
}
