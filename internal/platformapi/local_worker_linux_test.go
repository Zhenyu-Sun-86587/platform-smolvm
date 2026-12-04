package platformapi

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
)

func TestLocalWorkerObservation(t *testing.T) {
	s, db, owner, token := newTestAPIServer(t)
	route := customsmolvm.Route{InstanceID: "system", Bundle: "test"}
	cfg := s.Config
	cfg.StateDir = t.TempDir()
	cfg.Runtime.Custom = []customsmolvm.Route{route}
	serve := &controlTestRuntime{}
	s.Engine = lifecycle.New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route.Key(): serve}), cfg)

	type view struct {
		Status  string             `json:"observed_status"`
		Fresh   bool               `json:"fresh_budget"`
		Sample  *localWorkerSample `json:"sample"`
		Sampled *time.Time         `json:"sampled_at"`
	}
	read := func(path string) view {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		if path == "/v1/workers" {
			var list struct{ Items []view }
			if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Items) != 1 {
				t.Fatalf("unexpected list: %s", w.Body)
			}
			return list.Items[0]
		}
		var v view
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	if err := db.EnsureTemplate(t.Context(), registry.Template{ID: "test", Name: "test", Version: 1, ImageDigest: "image"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('m_local','local','test',1,1,'running','{"resources":{"cpu_count":2,"memory_mib":512,"storage_gib":3}}','{}',0)`); err != nil {
		t.Fatal(err)
	}
	v := read("/v1/workers")
	if v.Status != "ready" || !v.Fresh || v.Sample == nil || v.Sampled == nil || time.Since(*v.Sampled) > placement.DefaultSampleAge {
		t.Fatalf("missing local observation: %+v", v)
	}
	if b := v.Sample.Budget; v.Sample.Source != "local_host" || b.Physical == nil || b.Physical.MemoryMiB <= 0 || b.Physical.StorageBytes <= 0 ||
		b.AllocationSource != "machine_requests" || b.Allocated != (placement.Resources{VCPUs: 2, MemoryMiB: 512, StorageBytes: 3 << 30}) ||
		b.Pressure == nil || b.Pressure.HeadroomBytes == nil {
		t.Fatalf("incomplete host observation: %+v", v.Sample)
	}
	config, err := s.accountPlacement(t.Context())
	if err != nil || len(config.Workers) != 1 || config.Workers[0].ObservedState != v.Status {
		t.Fatalf("account placement diverges from Worker: %+v, %v", config.Workers, err)
	}
	serve.readyErr = rt.ErrUnavailable
	v = read("/v1/workers/local-worker")
	if v.Status != "unreachable" || v.Fresh || v.Sample != nil {
		t.Fatalf("offline local runtime: %+v", v)
	}
	serve.readyErr = nil
	socket := filepath.Join(t.TempDir(), "broker")
	s.Config.Runtime.Custom[0].WorkerSocket = socket
	v = read("/v1/workers/local-worker")
	if v.Status != "degraded" || v.Fresh || v.Sample != nil {
		t.Fatalf("offline configured broker: %+v", v)
	}

	t.Run("broker admission and pressure", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("Worker transport verifies a root-owned local peer")
		}
		ln, err := net.Listen("unixpacket", socket)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var budgetMode atomic.Int32
		go func() {
			defer close(done)
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				var request struct{ Method string }
				err = json.NewDecoder(conn).Decode(&request)
				if err == nil {
					reply := map[string]any{"protocol": "WorkerResource/1", "request_id": request.Method,
						"result": json.RawMessage(`{"state":"ready","host_boot_id":"boot","broker_session_id":"broker"}`)}
					if request.Method == "QueryWorkerBudget" {
						switch budgetMode.Load() {
						case 0:
							reply["result"] = json.RawMessage(`{"capacity":{"vcpus":18,"memory_mib":256,"storage_bytes":8192},"allocated":{"vcpus":10,"memory_mib":200,"storage_bytes":6000},"physical":{"vcpus":4,"memory_mib":160,"storage_bytes":16384},"storage_available_bytes":8192,"storage_min_free_bytes":1024,"pressure":{"level":"high","headroom_bytes":2048}}`)
						case 4:
							reply["result"] = json.RawMessage(`{"capacity":{}}`)
						case 3:
							reply["result"] = json.RawMessage(`{"capacity":{"vcpus":64,"memory_mib":86832,"storage_bytes":1099511627776},"allocated":{"vcpus":2,"memory_mib":512,"storage_bytes":3221225472},"physical":{"vcpus":4,"memory_mib":5427,"storage_bytes":68719476736},"storage_available_bytes":34359738368,"storage_min_free_bytes":1000,"pressure":{"level":"normal","headroom_bytes":123456789}}`)
						case 1:
							reply["result"] = json.RawMessage(`{"capacity":{"vcpus":18,"memory_mib":256,"storage_bytes":8192},"allocated":{"vcpus":10,"memory_mib":200,"storage_bytes":6000}}`)
						case 2:
							delete(reply, "result")
							reply["error"] = map[string]string{"code": "E_UNKNOWN_METHOD"}
						}
					}
					err = json.NewEncoder(conn).Encode(reply)
				}
				conn.Close()
				if err != nil {
					t.Error(err)
				}
			}
		}()
		t.Cleanup(func() { ln.Close(); <-done })
		v := read("/v1/workers/local-worker")
		if v.Status != "ready" || !v.Fresh || v.Sample == nil || v.Sample.Source != placement.SourceWorkerBudget {
			t.Fatalf("missing broker observation: %+v", v)
		}
		b := v.Sample.Budget
		if b.Pressure == nil || b.Pressure.Level != placement.PressureHigh || b.Allocated.VCPUs != 10 ||
			b.Physical == nil || b.Physical.VCPUs != 4 || b.Capacity.VCPUs != 16 {
			t.Fatalf("broker admission limits and physical pressure lost: %+v", b)
		}
		ctl, err := db.Control(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		s.Config.API.PublicOrigin = "https://sandbox.test"
		f := m12StorageFixture{Server: s, t: t, epoch: ctl.ControlEpoch}
		budgetMode.Store(3)
		s.EnableLocalCapacityAdmission()
		var preview capacityView
		f.request("GET", "/v1/system/oversubscription", "", "", token, 0, 200, &preview)
		if preview.Memory != 4 || preview.MaxRatios != (placement.CapacityRatios{CPU: 16, Memory: 16, Storage: 16}) || preview.Effective.MemoryMiB != 21708 {
			t.Fatal(preview)
		}
		req := registry.AcceptRequest{OrganizationID: fixtureOrganization(t, db, owner.ID), Kind: "create", Name: "needs-memory", TemplateID: "test", Epoch: ctl.ControlEpoch, PrincipalID: owner.ID, Key: "memory", Scope: "POST /v1/machines", Request: lifecycle.JSON(map[string]any{"resources": map[string]int{"memory_mib": 32768}})}
		if _, _, err := db.Accept(t.Context(), req); !errors.Is(err, rt.ErrResourcePressure) {
			t.Fatalf("default admission: %v", err)
		}
		f.request("PATCH", "/v1/system/oversubscription", `{"memory_ratio":7}`, "seven", token, 1, 200, &preview)
		if preview.Effective.MemoryMiB != 37989 || read("/v1/workers").Sample.Budget.Capacity.MemoryMiB != 37989 {
			t.Fatal(preview)
		}
		if _, _, err := db.Accept(t.Context(), req); err != nil {
			t.Fatalf("raised admission: %v", err)
		}
		budgetMode.Store(0)
		var capped capacityView
		f.request("PATCH", "/v1/system/oversubscription", `{"cpu_ratio":2,"memory_ratio":2,"storage_ratio":3}`, "ratios", token, 2, 200, &capped)
		if capped.BrokerCapacity == nil || capped.Effective.VCPUs != 8 || capped.Effective.MemoryMiB != 256 || capped.Effective.StorageBytes != 8192 || capped.MaxRatios.Memory != 1.6 {
			t.Fatal(capped)
		}
		updated := read("/v1/workers").Sample.Budget
		if updated.Capacity.VCPUs != 8 || updated.Allocated != b.Allocated || updated.MemoryOversubscribed == nil || !*updated.MemoryOversubscribed {
			t.Fatal(updated)
		}
		budgetMode.Store(1)
		v = read("/v1/workers/local-worker")
		if !v.Fresh || v.Sample == nil || v.Sample.Source != placement.SourceWorkerBudget || v.Sample.Budget.PhysicalSource != "local_host" ||
			v.Sample.Budget.Capacity.VCPUs != min(18, v.Sample.Budget.Physical.VCPUs*2) || v.Sample.Budget.Allocated.VCPUs != 10 || v.Sample.Budget.Pressure == nil {
			t.Fatalf("old admission ledger lost its counters or host pressure: %+v", v)
		}
		budgetMode.Store(4)
		v = read("/v1/workers/local-worker")
		if v.Fresh || v.Sample != nil || v.Status != "degraded" {
			t.Fatalf("invalid broker budget reported as fresh: %+v", v)
		}
		budgetMode.Store(2)
		v = read("/v1/workers/local-worker")
		if v.Status != "ready" || !v.Fresh || v.Sample == nil || v.Sample.Source != "local_host" || v.Sample.Budget.AllocationSource != "machine_requests" {
			t.Fatalf("old broker lacks host fallback: %+v", v)
		}
	})
}

func TestLiveOversubscription(t *testing.T) {
	s, db, owner, token := newTestAPIServer(t)
	ctx := t.Context()
	cfg := s.Config
	cfg.StateDir = t.TempDir()
	cfg.API.PublicOrigin = "https://sandbox.test"
	s.Engine = lifecycle.New(db, rt.NewResolver(&controlTestRuntime{}, nil), cfg)
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f := m12StorageFixture{Server: s, t: t, epoch: ctl.ControlEpoch}
	read := issueScopedToken(t, s, db, owner, "read", auth.Scope{Access: auth.AccessRead})
	const path = "/v1/system/oversubscription"
	var initial, updated, replay capacityView
	f.request("GET", path, "", "", read, 0, 403, nil)
	f.request("GET", path, "", "", token, 0, 200, &initial)
	if !initial.Editable || initial.CPU != 4 || initial.Revision != 1 || initial.Physical.VCPUs < 1 {
		t.Fatal(initial)
	}
	for _, body := range []string{`{}`, `{"cpu_ratio":0.99}`, `{"memory_ratio":16.1}`, `{"storage_ratio":null}`, `{"ratio":3}`} {
		f.request("PATCH", path, body, "invalid", token, 1, 400, nil)
	}
	const patch = `{"cpu_ratio":2,"memory_ratio":1.5,"storage_ratio":3}`
	f.request("PATCH", path, patch, "apply", read, 1, 403, nil)
	f.request("PATCH", path, patch, "apply", token, 1, 200, &updated)
	f.request("PATCH", path, patch, "apply", token, 1, 200, &replay)
	if replay != updated || updated.Revision != 2 || updated.Effective.VCPUs != initial.Physical.VCPUs*2 ||
		updated.Effective.MemoryMiB != (initial.Physical.MemoryMiB*3+1)/2 || updated.Effective.StorageBytes != 3*initial.Physical.StorageBytes {
		t.Fatal(updated, replay)
	}
	f.request("PATCH", path, `{"cpu_ratio":1}`, "stale", token, 1, 409, nil)
	s.Engine = lifecycle.New(db, rt.NewResolver(&controlTestRuntime{}, nil), cfg)
	f.request("GET", path, "", "", token, 0, 200, &replay)
	if replay != updated {
		t.Fatal("policy changed on restart", replay)
	}
	var workers struct {
		Items []struct{ Sample localWorkerSample }
	}
	f.request("GET", "/v1/workers", "", "", token, 0, 200, &workers)
	cap := workers.Items[0].Sample.Budget.Capacity
	if cap.VCPUs != updated.Effective.VCPUs || cap.MemoryMiB != updated.Effective.MemoryMiB || cap.StorageBytes != updated.Effective.StorageBytes {
		t.Fatal(cap)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "quota", Name: "quota", Version: 1, ImageDigest: "image"}); err != nil {
		t.Fatal(err)
	}
	request := registry.AcceptRequest{OrganizationID: fixtureOrganization(t, db, owner.ID), Kind: "create", Name: "first", TemplateID: "quota", Epoch: ctl.ControlEpoch, PrincipalID: owner.ID, Key: "first", Scope: "POST /v1/machines",
		Request: lifecycle.JSON(map[string]any{"resources": map[string]int64{"cpu_count": cap.VCPUs}})}
	if _, _, err := db.Accept(ctx, request); err != nil {
		t.Fatal(err)
	}
	request.Name, request.Key = "second", "second"
	request.Request = json.RawMessage(`{"resources":{"cpu_count":1}}`)
	if _, _, err := db.Accept(ctx, request); !errors.Is(err, rt.ErrResourcePressure) {
		t.Fatalf("admission over limit: %v", err)
	}
	f.request("PATCH", path, `{"cpu_ratio":3}`, "grow", token, 2, 200, nil)
	if _, _, err := db.Accept(ctx, request); err != nil {
		t.Fatal("retry after increasing live capacity", err)
	}
	for _, resources := range []map[string]int64{{"memory_mib": updated.Effective.MemoryMiB + 1}, {"storage_gib": (updated.Effective.StorageBytes >> 30) + 1}} {
		request.Name, request.Key = "oversized", "oversized"
		request.Request = lifecycle.JSON(map[string]any{"resources": resources})
		if _, _, err := db.Accept(ctx, request); !errors.Is(err, rt.ErrResourcePressure) {
			t.Errorf("admitted %v: %v", resources, err)
		}
	}

}
