package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
)

func TestMachineViewSeparatesPowerHealthAndCapabilityEvidence(t *testing.T) {
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = db.EnsureTemplate(ctx, registry.Template{ID: "t1", Name: "t", Version: 1, ImageDigest: "sha256:x", Capabilities: json.RawMessage(`{"live_fork":{"supported":true},"state.hibernate":{"supported":true}}`)})
	if err != nil {
		t.Fatal(err)
	}
	s := Server{Engine: &lifecycle.Engine{DB: db, Config: config.Defaults()}}
	now := time.Now().UTC()
	m := registry.Machine{TemplateID: "t1", Spec: json.RawMessage(`{}`), ObservedAt: &now, ObservedState: "paused", CurrentBinding: &registry.Binding{Observation: registry.Observation{GuestManagementStatus: "unknown"}}}
	v, err := s.viewMachine(ctx, m, false)
	if err != nil || v.PowerState != "unknown" || v.Capabilities["live_fork"].Status != "supported" || v.Capabilities["state.hibernate"].Supported {
		t.Fatal(v, err)
	}
	m.ObservedState = "running"
	m.CurrentBinding.RuntimeBundleID = "bundle"
	m.CurrentBinding.RuntimeInstanceID = "serve"
	m.CurrentBinding.PowerState = "running"
	m.CurrentBinding.Health = json.RawMessage(`{"vm":"running","guest_management":"unavailable","workload":"failed","workload_error":{"code":"WORKLOAD_START_FAILED","message":"entrypoint"}}`)
	v, err = s.viewMachine(ctx, m, false)
	if err != nil || v.PowerState != "running" || v.Health.Workload != "failed" || v.Health.GuestManagement != "unavailable" ||
		v.Capabilities["live_fork"].Supported || v.Capabilities["state.hibernate"].Status != "unknown" {
		t.Fatal(v, err)
	}
}

func TestMachineGetAndExecWaitProjectOneVerifiedStatePointHandshake(t *testing.T) {
	s, db, owner, token := newTestAPIServer(t)
	ctx := t.Context()
	socket := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	bundle := "sha256:" + strings.Repeat("a", 64)
	var handshakes, connections atomic.Int32
	var wrongReader atomic.Bool
	serve := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/runtime-ext/v1/capabilities" {
			t.Errorf("unexpected Serve request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		handshakes.Add(1)
		h := customsmolvm.Handshake{
			Schema: "runtime-ext/v1", RouteID: "deep", RuntimeInstanceID: "serve",
			BundleDigest: bundle, StateReaderID: "reader", RequiredFeatures: []string{},
			Protocols: map[string]int{"RuntimeBundle": 1, "WorkerResource": 1, "StatePoint": 1, "CaptureControl": 1,
				"GuestIdentity": 1, "NetworkAttachment": 1, "BlockAttachment": 1},
			Capabilities: map[string]rt.Capability{
				"state.checkpoint": {Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: "managed-block-v1"},
				"state.hibernate":  {Status: "unsupported", ReasonCode: "GUEST_PROFILE_UNSUPPORTED"},
				"state.restore":    {Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: "different-profile"},
			},
		}
		if wrongReader.Load() {
			h.StateReaderID = "wrong-reader"
		}
		_ = json.NewEncoder(w).Encode(h)
	}), ConnState: func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}}
	go serve.Serve(listener)
	t.Cleanup(func() { _ = serve.Close() })
	route := customsmolvm.Route{InstanceID: "serve", Bundle: bundle, Reader: "reader", Socket: socket}
	adapter, err := customsmolvm.New(route)
	if err != nil {
		t.Fatal(err)
	}
	s.Engine = lifecycle.New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route.Key(): adapter}), s.Config)
	if err := db.RegisterRuntime(ctx, route.Key(), socket, json.RawMessage(`{"contracts":{"state_reader_id":"reader","managed_authorized_scope":1}}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t_view", Name: "view", Version: 1, ImageDigest: bundle}); err != nil {
		t.Fatal(err)
	}
	ref := rt.ExecutionRef{InstanceID: "instance", IncarnationID: "incarnation", ExecutionEpoch: 3}
	proof := lifecycle.JSON(map[string]any{"exec_stream": rt.GuestExecStreamEvidence{Execution: ref, Supported: true}})
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('m_view','view','t_view',1,1,'running','{}','{}',0),
			('m_different','different','t_view',1,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,execution_epoch,incarnation_id,power_state,observed_at,
			guest_management_status,guest_management_evidence_json)
		VALUES ('binding','m_view',1,'view','current','tasks','spec','serve',?,?,?,?, 'running',?,'ready',?);
		UPDATE machines SET current_binding_id='binding' WHERE id='m_view'`,
		bundle, ref.InstanceID, ref.ExecutionEpoch, ref.IncarnationID, time.Now().UnixMilli(), string(proof)); err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "m_view", "m_different")
	request := func(path, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		req, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		r := httptest.NewRequestWithContext(req, http.MethodGet, "/v1/machines/m_view"+path, nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		return w
	}
	for i, suffix := range []string{"", "/wait?until=exec"} {
		w := request(suffix, token)
		var v machineView
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatalf("%s: %d %s", suffix, w.Code, w.Body)
		}
		if h, c := handshakes.Load(), connections.Load(); h != int32(i+1) || c != h {
			t.Fatalf("%s: %d Serve connections and %d handshakes", suffix, c, h)
		}
		if !v.Capabilities["state.checkpoint"].Supported || v.Capabilities["state.hibernate"].ReasonCode != "GUEST_PROFILE_UNSUPPORTED" ||
			v.Capabilities["state.restore"].Status != "unknown" || v.Capabilities["state.rollback"].Status != "unknown" {
			t.Fatalf("StatePoint projection: %+v", v.Capabilities)
		}
	}
	scoped := issueScopedToken(t, s, db, owner, "different-machine", auth.Scope{Access: auth.AccessRead, MachineID: "m_different"})
	if w := request("/wait?until=exec", scoped); w.Code != http.StatusForbidden || handshakes.Load() != 2 {
		t.Fatalf("wrong-machine wait reached Serve: %d %s", w.Code, w.Body)
	}
	wrongReader.Store(true)
	w := request("", token)
	var v machineView
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil ||
		v.Capabilities["state.checkpoint"].Status != "unknown" || handshakes.Load() != 3 {
		t.Fatalf("wrong reader qualified the view: %d %s", w.Code, w.Body)
	}
	if err := s.machineStatePointProfile(ctx, "m_view", rt.VMSnapshot); !errors.Is(err, rt.ErrUnsupported) || handshakes.Load() != 4 {
		t.Fatalf("wrong reader qualified StatePoint admission: %v", err)
	}
}
