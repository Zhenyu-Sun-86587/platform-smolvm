package platformapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type controlTestRuntime struct {
	rt.Adapter
	rt.NativeLauncher
	readyErr error
	version  string
}

func (r *controlTestRuntime) Health(context.Context) (rt.Health, error) {
	return rt.Health{Status: "ok", Version: r.version}, nil
}

func (r *controlTestRuntime) Ready(context.Context) error { return r.readyErr }

func (r *controlTestRuntime) RuntimeStatus(ctx context.Context) (rt.Health, map[string]rt.Capability, error) {
	supported := rt.Capability{Supported: true, Status: "supported", ContractVersion: 1}
	health, _ := r.Health(ctx)
	return health, map[string]rt.Capability{
		rt.SystemBootCapability: supported, "state.checkpoint": supported,
	}, r.readyErr
}

func TestControlSystemOnly(t *testing.T) {
	worker := &controlTestRuntime{version: "system-3.2"}
	f := newM12StorageFixture(t, worker)
	read := func(maintenance, ready bool) {
		t.Helper()
		var result struct {
			Ready        bool                     `json:"runtime_ready"`
			Version      string                   `json:"runtime_version"`
			Maintenance  bool                     `json:"maintenance"`
			Capabilities map[string]rt.Capability `json:"capabilities"`
		}
		f.request("GET", "/v1/control", "", "", f.readToken, 0, http.StatusOK, &result)
		if result.Ready != ready || result.Maintenance != maintenance ||
			result.Capabilities[rt.SystemBootCapability].Supported != ready ||
			result.Capabilities["state.checkpoint"].Supported != ready ||
			(ready && result.Version != "system-3.2") {
			t.Fatalf("unexpected control response: %+v", result)
		}
	}
	read(false, true)
	route := rt.BundleRoute{InstanceID: "m12-serve", BundleID: "m12-bundle"}
	official := &controlTestRuntime{version: "legacy", readyErr: rt.ErrUnavailable}
	f.Engine = lifecycle.New(f.DB, rt.NewResolver(official, map[rt.BundleRoute]rt.Adapter{route: worker}), f.Config)
	f.controlRuntimeCache.expires = time.Time{}
	read(false, true)
	worker.readyErr = rt.ErrUnavailable
	f.controlRuntimeCache.expires = time.Time{}
	read(false, false)
	if _, err := f.DB.SetMaintenance(t.Context(), true, "operator requested"); err != nil {
		t.Fatal(err)
	}
	read(true, false)
	worker.readyErr = nil
	f.controlRuntimeCache.expires = time.Time{}
	read(true, true)
}

func TestControlRemoteWorkerSample(t *testing.T) {
	ctx := t.Context()
	f := newM12StorageFixture(t)
	route := rt.BundleRoute{InstanceID: "remote-system", WorkerID: "worker-b", LocalInstanceID: "remote-serve", BundleID: "worker-bundle"}
	// No live RPC methods: the authenticated Worker sample must suffice.
	f.Engine = lifecycle.New(f.DB, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: &placementAPIRuntime{}}), f.Config)
	if err := f.DB.RegisterWorker(ctx, registry.Worker{ID: route.WorkerID, Name: "worker-b"}); err != nil {
		t.Fatal(err)
	}
	if err := f.DB.EnrollWorker(ctx, registry.WorkerEnrollment{WorkerID: route.WorkerID, Generation: 1,
		Authority: f.epoch, CertificateFingerprint: "worker-pin"}); err != nil {
		t.Fatal(err)
	}
	if err := f.DB.RegisterRuntime(ctx, route, "/test/worker", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	sample := placement.Sample{WorkerID: route.WorkerID, ControlEpoch: f.epoch, EnrollmentGeneration: 1, Sequence: 1,
		Source: placement.SourceWorkerBudget, QueryNonce: "nonce", Reconciled: true,
		Session:  placement.Session{HostBootID: "boot", BrokerSessionID: "broker", NodeSessionID: "node"},
		Pressure: &placement.Pressure{AvailableMemoryMiB: 2048, DiskFreeBytes: 8 << 30},
		Budget:   placement.Budget{Capacity: placement.Resources{VCPUs: 2, MemoryMiB: 2048, StorageBytes: 8 << 30}},
		Profiles: []placement.RuntimeProfile{{RuntimeInstanceID: route.InstanceID, LocalInstanceID: route.LocalInstanceID, BundleID: route.BundleID,
			RuntimeProcessID: "process", Ready: true, Architecture: "x86_64", Hypervisor: "kvm", RuntimeVersion: "serve-4",
			Capabilities: []string{"state.restore"}}}}
	if err := f.DB.RecordWorkerSample(ctx, sample, placement.Query{Nonce: sample.QueryNonce, StartedAt: time.Now(), CompletedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	status, err := f.observeRuntimeStatus(ctx)
	if err != nil || !status.Ready || status.Health.Version != "serve-4" ||
		!status.Capabilities["state.restore"].Supported || status.Capabilities[rt.SystemBootCapability].Supported {
		t.Fatalf("fresh remote status = %+v, %v", status, err)
	}
	if _, err := f.DB.DB().ExecContext(ctx, "UPDATE worker_samples SET oldest_sample_at=0 WHERE worker_id=?", route.WorkerID); err != nil {
		t.Fatal(err)
	}
	status, err = f.observeRuntimeStatus(ctx)
	if err != nil || status.Ready || status.Capabilities["state.restore"].Supported {
		t.Fatalf("stale remote status = %+v, %v", status, err)
	}
}

func (*controlTestRuntime) NativeStopContract() bool { return true }

func TestControlSystemDefaultsAndInventory(t *testing.T) {
	ctx := t.Context()
	system := &controlTestRuntime{version: "system"}
	f := newM12StorageFixture(t, system)
	owner, err := f.Auth.Bootstrap(ctx, "owner", "storage-test-fixture")
	if err != nil {
		t.Fatal(err)
	}
	token := issueScopedToken(t, f.Server, f.DB, owner, "admin", auth.Scope{Access: auth.AccessManage})
	if _, err := f.DB.DB().ExecContext(ctx, `UPDATE templates SET spec_json='{"boot_mode":"system","root_generation_id":"root"}', image_digest=? WHERE id='m12'`, m12TestDigest); err != nil {
		t.Fatal(err)
	}
	read := func(want rt.BootMode) map[string]rt.Capability {
		t.Helper()
		f.controlRuntimeCache.expires = time.Time{}
		var control struct {
			BootMode     rt.BootMode              `json:"default_boot_mode"`
			Capabilities map[string]rt.Capability `json:"capabilities"`
		}
		f.request("GET", "/v1/control", "", "", token, 0, http.StatusOK, &control)
		if control.BootMode != want {
			t.Fatalf("control boot mode %q, want %q", control.BootMode, want)
		}
		return control.Capabilities
	}

	read(rt.BootSystem)
	var updated settings
	f.request("PATCH", "/v1/system/settings", `{"default_idle_seconds":42}`, "idle", token, 1, http.StatusOK, &updated)
	if updated.BootMode != rt.BootSystem {
		t.Fatalf("settings PATCH lost the effective default: %+v", updated)
	}
	saved, err := f.readSettings(ctx, f.DB.ReadDB())
	if err != nil || saved.BootMode != "" {
		t.Fatalf("unrelated PATCH pinned the inferred default: %+v, %v", saved, err)
	}

	if _, err := f.DB.DB().ExecContext(ctx, `UPDATE runtime_bindings SET observed_at=?, power_state='running', capability_profile_id='managed-parked-v1',health_json='{"native_stop_barrier":true}' WHERE id='m12-binding'`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	control := read(rt.BootSystem)
	var profiles struct{ Items []registry.RuntimeProfile }
	f.request("GET", "/v1/runtime-profiles", "", "", token, 0, http.StatusOK, &profiles)
	if len(profiles.Items) != 1 {
		t.Fatalf("runtime profiles: %+v", profiles)
	}
	for _, key := range []string{"state.checkpoint", "lifecycle.standby", "lifecycle.standby_wake", "lifecycle.stop"} {
		if !control[key].Supported || !profiles.Items[0].Capabilities[key].Supported {
			t.Errorf("%s: control %+v, route %+v", key, control[key], profiles.Items[0].Capabilities[key])
		}
	}
	if _, err := f.DB.DB().ExecContext(ctx, `UPDATE runtime_bindings SET observed_at=1 WHERE id='m12-binding'`); err != nil {
		t.Fatal(err)
	}
	if c := read(rt.BootSystem)["lifecycle.stop"]; c.Supported {
		t.Fatal("stale native inventory still counted", c)
	}

	if err := f.DB.EnsureTemplate(ctx, registry.Template{ID: "legacy", Name: "OCI", Version: 1, ImageDigest: "image"}); err != nil {
		t.Fatal(err)
	}
	route := rt.BundleRoute{InstanceID: "m12-serve", BundleID: "m12-bundle"}
	official := &controlTestRuntime{version: "official", readyErr: rt.ErrUnavailable}
	f.Engine = lifecycle.New(f.DB, rt.NewResolver(official, map[rt.BundleRoute]rt.Adapter{route: system}), f.Config)
	read(rt.BootSystem)
	official.readyErr = nil
	read(rt.BootOCI)
	f.request("PATCH", "/v1/system/settings", `{"default_boot_mode":"oci"}`, "explicit-oci", token, 2, http.StatusOK, nil)
	official.readyErr = rt.ErrUnavailable
	read(rt.BootOCI)
}
