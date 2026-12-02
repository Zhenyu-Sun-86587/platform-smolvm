package platformapi

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
)

func TestLocalWorkerObservation(t *testing.T) {
	s, db, _, token := newTestAPIServer(t)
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
			b.Physical == nil || b.Physical.VCPUs != 4 || b.Capacity.VCPUs != 18 {
			t.Fatalf("broker admission limits and physical pressure lost: %+v", b)
		}
		budgetMode.Store(1)
		v = read("/v1/workers/local-worker")
		if !v.Fresh || v.Sample == nil || v.Sample.Source != placement.SourceWorkerBudget || v.Sample.Budget.PhysicalSource != "local_host" ||
			v.Sample.Budget.Capacity.VCPUs != 18 || v.Sample.Budget.Allocated.VCPUs != 10 || v.Sample.Budget.Pressure == nil {
			t.Fatalf("old admission ledger lost its counters or host pressure: %+v", v)
		}
		budgetMode.Store(2)
		v = read("/v1/workers/local-worker")
		if v.Status != "ready" || !v.Fresh || v.Sample == nil || v.Sample.Source != "local_host" || v.Sample.Budget.AllocationSource != "machine_requests" {
			t.Fatalf("old broker lacks host fallback: %+v", v)
		}
	})
}
