package platformapi

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
	"sandbox-platform/internal/snapshots"
)

func TestHostMemoryOptions(t *testing.T) {
	root := t.TempDir()
	put := func(path, value string) {
		t.Helper()
		file := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	v := hostMemoryOptions(root)
	if v.Capabilities != (memoryCapabilities{THPMode: "unavailable"}) || v.Telemetry.KSMStatus != "idle" {
		t.Fatal(v)
	}
	put("mm/transparent_hugepage/enabled", "always [madvise] never\n")
	put("mm/ksm/run", "1\n")
	put("mm/ksm/pages_sharing", "256\n")
	put("smolvm_cow/abi", "abi_id=smolvm_cow_v1\nsyscall_nr=500\nlayout_sha256=03e38c51fd9ac381993e22a9e9116060a0d867f39da57de3b717a2c6fa3a37a2\n")
	put("smolvm_cow/features", "0x7\n")
	v = hostMemoryOptions(root)
	if v.Capabilities != (memoryCapabilities{THPMode: "madvise", THPAvailable: true, KernelCowABI: true, KernelCowPMDSupported: true, KSMAvailable: true}) ||
		v.Telemetry != (memoryTelemetry{true, 256, float64(os.Getpagesize()) / 4096, "running"}) {
		t.Fatal(v)
	}
	put("smolvm_cow/features", "0x3")
	put("mm/transparent_hugepage/enabled", "always madvise [never]")
	put("mm/ksm/run", "2")
	v = hostMemoryOptions(root)
	if v.Capabilities.KernelCowPMDSupported || !v.Capabilities.THPAvailable || v.Telemetry.KSMActive || !v.Capabilities.KSMAvailable || v.Capabilities.THPMode != "never" {
		t.Fatal(v)
	}
	put("smolvm_cow/features", "0x4")
	put("smolvm_cow/abi", "obsolete")
	if c := hostMemoryOptions(root).Capabilities; c.KernelCowABI || c.KernelCowPMDSupported {
		t.Fatal(c)
	}
}

const memoryOptionsPath = "/v1/system/memory-options"

type memoryAPIFixture struct {
	*Server
	t             *testing.T
	epoch, secret string
}

func newMemoryAPIFixture(t *testing.T) *memoryAPIFixture {
	t.Helper()
	s, db, owner, _ := newTestAPIServer(t)
	s.Config.API.PublicOrigin = "https://sandbox.test"
	ctl, err := db.Control(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.Auth.Session(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	return &memoryAPIFixture{s, t, ctl.ControlEpoch, session}
}

func (f *memoryAPIFixture) request(method, body, key string, rev int, status int, omit string) memoryOptionsView {
	f.t.Helper()
	r := httptest.NewRequest(method, f.Config.API.PublicOrigin+memoryOptionsPath, strings.NewReader(body))
	r.AddCookie(&http.Cookie{Name: f.sessionCookie().Name, Value: f.secret})
	r.Header.Set("Origin", f.Config.API.PublicOrigin)
	r.Header.Set("X-CSRF-Token", csrf(f.secret))
	r.Header.Set("If-Control-Epoch", f.epoch)
	r.Header.Set("If-Match", fmt.Sprintf("\"%d\"", rev))
	r.Header.Set("Idempotency-Key", key)
	r.Header.Del(omit)
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	if w.Code != status {
		f.t.Fatalf("%s %s: %d, want %d: %s", method, body, w.Code, status, w.Body)
	}
	var view memoryOptionsView
	if status == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
			f.t.Fatal(err)
		}
	}
	return view
}

func TestMemoryOptionsHTTP(t *testing.T) {
	f := newMemoryAPIFixture(t)
	f.request("GET", "", "", 0, 401, "Cookie")
	initial := f.request("GET", "", "", 0, 200, "")
	if !initial.Editable || initial.Revision != 1 || initial.memoryOptions != (memoryOptions{}) || initial.Capabilities.WorkerRPCSupported {
		t.Fatal(initial)
	}
	const patch = `{"hugepage_2mb":true}`
	for header, status := range map[string]int{"Origin": 403, "X-CSRF-Token": 403, "If-Match": 400, "Idempotency-Key": 400, "If-Control-Epoch": 400} {
		f.request("PATCH", patch, "invalid", 1, status, header)
	}
	owner, err := f.Auth.AuthenticateSession(t.Context(), f.secret)
	if err != nil {
		t.Fatal(err)
	}
	owner.Scope.Access = auth.AccessRead
	reader := *f
	reader.secret, err = f.Auth.Session(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	reader.request("GET", "", "", 0, 403, "")
	reader.request("PATCH", patch, "denied", 1, 403, "")
	for _, body := range []string{`{}`, `null`, `{"typo":true}`, `{"hugepage_2mb":1}`, `{"trusted_ksm":true,"hugepage_2mb":null}`} {
		f.request("PATCH", body, "invalid", 1, 400, "")
	}
	first := f.request("PATCH", patch, "one", 1, 200, "")
	if first.memoryOptions != (memoryOptions{true, false}) || first.Revision != 2 {
		t.Fatal(first)
	}
	f.request("PATCH", `{"trusted_ksm":true}`, "stale", 1, 409, "")
	both := f.request("PATCH", `{"trusted_ksm":true}`, "two", 2, 200, "")
	if both.memoryOptions != (memoryOptions{true, true}) || both.Revision != 3 {
		t.Fatal(both)
	}

	// Reopen the actual SQLite file with a new HTTP server; even the issued session survives.
	var dbPath string
	if err = f.DB.ReadDB().QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&dbPath); err != nil {
		t.Fatal(err)
	}
	if err = f.DB.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := registry.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.Server = New(lifecycle.New(db, rt.NewResolver(nil, nil), f.Config), &snapshots.Catalog{DB: db}, nil)
	again := f.request("GET", "", "", 0, 200, "")
	if again.memoryOptions != both.memoryOptions || again.Revision != 3 {
		t.Fatal(again)
	}
	// Exercise replay with the reopened installation’s current control epoch.
	ctl, err := db.Control(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f.epoch = ctl.ControlEpoch
	const off = `{"trusted_ksm":false,"hugepage_2mb":false}`
	disabled := f.request("PATCH", off, "disable", 3, 200, "")
	replay := f.request("PATCH", off, "disable", 3, 200, "")
	if disabled != replay || disabled.memoryOptions != (memoryOptions{}) || disabled.Revision != 4 {
		t.Fatal(disabled, replay)
	}
}

func TestMemoryOptionsWorkerUpgrade(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("workerclient requires a root-owned local peer")
	}
	f := newMemoryAPIFixture(t)
	socket := filepath.Join(t.TempDir(), "worker.sock")
	ln, err := net.Listen("unixpacket", socket)
	if err != nil {
		t.Fatal(err)
	}
	f.Config.Runtime.Custom = []customsmolvm.Route{{WorkerSocket: socket, Bundle: "bundle"}}
	var upgraded, failSet atomic.Bool
	var writes atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		flags := memoryOptions{TrustedKSM: true} // deploy opt-in on the upgraded binary
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var q struct {
				Protocol  string
				RequestID string `json:"request_id"`
				Method    string
				Payload   json.RawMessage
			}
			err = json.NewDecoder(conn).Decode(&q)
			if err != nil {
				t.Error(err)
				conn.Close()
				return
			}
			reply := map[string]any{"protocol": "WorkerResource/1", "request_id": q.RequestID}
			if q.Protocol != "WorkerResource/1" {
				t.Errorf("wrong protocol: %+v", q)
			}
			if !upgraded.Load() {
				reply["error"] = map[string]string{"code": "E_CAPABILITY_UNSUPPORTED", "message": "worker resource method is unavailable"}
			} else if q.Method == "SetMemoryOptions" && failSet.Load() {
				reply["error"] = map[string]string{"code": "E_HOST_IO"}
			} else {
				switch q.Method {
				case "SetMemoryOptions":
					var patch map[string]bool
					if err = json.Unmarshal(q.Payload, &patch); err != nil || len(patch) == 0 {
						t.Errorf("expected policy override: %s", q.Payload)
					}
					if v, ok := patch["hugepage_2mb"]; ok {
						flags.Hugepage2MB = v
					}
					if v, ok := patch["trusted_ksm"]; ok {
						flags.TrustedKSM = v
					}
					writes.Add(1)
				case "GetMemoryOptions":
					if string(q.Payload) != "{}" {
						t.Errorf("invalid get payload: %s", q.Payload)
					}
				default:
					t.Errorf("unexpected method: %s", q.Method)
				}
				reply["result"] = map[string]any{"hugepage_2mb_enabled": flags.Hugepage2MB, "trusted_ksm_enabled": flags.TrustedKSM,
					"ksm_available": true, "ksm_active": flags.TrustedKSM, "pages_sharing": uint64(256), "ksm_status": "sample"}
			}
			if err = json.NewEncoder(conn).Encode(reply); err != nil {
				t.Error(err)
			}
			conn.Close()
		}
	}()
	t.Cleanup(func() { ln.Close(); <-done })
	upgraded.Store(true)
	bootstrap := f.request("GET", "", "", 0, 200, "")
	if !bootstrap.TrustedKSM || !bootstrap.Capabilities.WorkerRPCSupported {
		t.Fatal(bootstrap)
	}
	upgraded.Store(false)
	const patch = `{"hugepage_2mb":true}`
	old := f.request("PATCH", patch, "old", 1, 200, "")
	if old.Capabilities.WorkerRPCSupported || !old.Hugepage2MB || old.TrustedKSM || writes.Load() != 0 {
		t.Fatal(old)
	}
	upgraded.Store(true)
	if !f.request("GET", "", "", 0, 200, "").PendingApply {
		t.Fatal("missing pending worker delivery")
	}
	f.reconcileMemoryOptions(t.Context())
	f.reconcileMemoryOptions(t.Context())
	if writes.Load() != 1 {
		t.Fatal("upgrade reconciliation did not converge", writes.Load())
	}
	if current := f.request("GET", "", "", 0, 200, ""); !current.TrustedKSM || !current.Hugepage2MB {
		t.Fatal("upgrade overwrote an untouched deployment setting", current)
	}
	const ksm = `{"trusted_ksm":true}`
	failSet.Store(true)
	f.request("PATCH", ksm, "retry", 2, 503, "")
	failSet.Store(false)
	updated := f.request("PATCH", ksm, "retry", 2, 200, "")
	if updated.memoryOptions != (memoryOptions{true, true}) || updated.Revision != 3 || !updated.Telemetry.KSMActive || updated.Telemetry.PagesSharing != 256 || writes.Load() != 2 {
		t.Fatal(updated)
	}
	f.request("PATCH", `{"trusted_ksm":false}`, "stale", 2, 409, "")
	f.request("PATCH", `{"trusted_ksm":false,"hugepage_2mb":false}`, "off", 3, 200, "")
	if replay := f.request("PATCH", ksm, "retry", 2, 200, ""); replay != updated || writes.Load() != 3 {
		t.Fatal(replay, writes.Load())
	}
	if current := f.request("GET", "", "", 0, 200, ""); current.memoryOptions != (memoryOptions{}) || current.Telemetry.KSMActive {
		t.Fatal(current)
	}
}
