package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

type placementAPIRuntime struct {
	rt.Adapter
	rt.NativeLauncher
}

type localLaunchRuntime struct {
	placementAPIRuntime
	cow bool
}

func (r *localLaunchRuntime) SystemLaunchCapabilities(context.Context) (rt.SystemLaunchProfiles, error) {
	return rt.SystemLaunchProfiles{Boot: rt.Capability{Supported: true}, KernelCow: rt.Capability{Supported: r.cow}}, nil
}

func TestHTTPPlacementAndWorkerMaintenance(t *testing.T) {
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("3", 64)
	bundle := "sha256:" + strings.Repeat("4", 64)
	if err = db.EnsureTemplate(ctx, registry.Template{ID: "template", Name: "System", Version: 1, ImageDigest: digest,
		Spec: json.RawMessage(`{"boot_mode":"system","root_generation_id":"legacy-local-root"}`)}); err != nil {
		t.Fatal(err)
	}

	conf := config.Defaults()
	adapters := map[rt.BundleRoute]rt.Adapter{}
	var warmRoute rt.BundleRoute
	var warmSample placement.Sample
	for _, id := range []string{"worker-a", "worker-b"} {
		route := rt.BundleRoute{WorkerID: id, InstanceID: "global-" + id, LocalInstanceID: "same-serve", BundleID: bundle}
		localRoot := "root-" + id
		conf.Nodes = append(conf.Nodes, config.Node{ID: id, Routes: []config.NodeRoute{{Route: nodeproto.Route{RuntimeInstanceID: route.InstanceID,
			LocalInstanceID: route.LocalInstanceID, BundleDigest: bundle}, Reader: "reader", Artifacts: map[string]string{digest: localRoot}}}})
		if err = db.RegisterWorker(ctx, registry.Worker{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
		if err = db.EnrollWorker(ctx, registry.WorkerEnrollment{WorkerID: id, Generation: 1, CertificateFingerprint: "pin-" + id, Authority: control.ControlEpoch}); err != nil {
			t.Fatal(err)
		}
		if err = db.RegisterRuntime(ctx, route, "/run/same-serve.sock", json.RawMessage(`{"contracts":{"state_reader_id":"reader"}}`)); err != nil {
			t.Fatal(err)
		}
		if err = db.RecordArtifactPlacement(ctx, id, route.InstanceID, bundle, digest, localRoot, 1<<30); err != nil {
			t.Fatal(err)
		}
		sample := placement.Sample{WorkerID: id, ControlEpoch: control.ControlEpoch, EnrollmentGeneration: 1, Sequence: 1, Source: placement.SourceWorkerBudget, QueryNonce: "nonce-" + id, Reconciled: true,
			Session:  placement.Session{HostBootID: "host-" + id, BrokerSessionID: "broker-" + id, NodeSessionID: "node-" + id},
			Pressure: &placement.Pressure{AvailableMemoryMiB: 8192, DiskFreeBytes: 1 << 38}, Budget: placement.Budget{Capacity: placement.Resources{VCPUs: 8, MemoryMiB: 8192, StorageBytes: 1 << 38, HeavySlots: 1}},
			Profiles: []placement.RuntimeProfile{{RuntimeInstanceID: route.InstanceID, LocalInstanceID: route.LocalInstanceID, BundleID: bundle, Ready: true, RuntimeProcessID: "serve-process",
				Reader: "reader", Architecture: "x86_64", Hypervisor: "kvm", Capabilities: []string{rt.SystemBootCapability}, Artifacts: []string{digest}}}}
		if id == "worker-b" {
			sample.Budget.Capacity.HeavySlots = 2
			sample.Profiles[0].Networks = []placement.Network{{ID: "remote-only", CIDR: "10.24.0.0/24"}}
			sample.Profiles[0].Capabilities = append(sample.Profiles[0].Capabilities, rt.KernelCowLaunchCapability, rt.LiveComputeGrowthCapability)
			warmRoute, warmSample = route, sample
		}
		if err = db.RecordWorkerSample(ctx, sample, placement.Query{Nonce: sample.QueryNonce, StartedAt: time.Now(), CompletedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		adapters[route] = &placementAPIRuntime{}
	}
	localRoute := rt.BundleRoute{InstanceID: "local-serve", BundleID: bundle}
	local := &localLaunchRuntime{}
	adapters[localRoute] = local
	if err := db.RegisterRuntime(ctx, localRoute, "/run/local.sock", json.RawMessage(`{"contracts":{"state_reader_id":"reader"}}`)); err != nil {
		t.Fatal(err)
	}
	server := New(lifecycle.New(db, rt.NewResolver(nil, adapters), conf), &snapshots.Catalog{DB: db}, nil)
	p, err := server.Auth.Bootstrap(ctx, "owner", "bounded-test-password")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, token, err := server.Auth.IssueTokenTx(ctx, tx, p, "admin", auth.Scope{Access: auth.AccessManage}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body, key, revision string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = server.ManagementHost()
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		if revision != "" {
			r.Header.Set("If-Match", revision)
		}
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	t.Run("local launch capability and idempotent replay", func(t *testing.T) {
		post := func(key, want string) string {
			t.Helper()
			body := fmt.Sprintf(`{"name":%q,"template_id":"template","runtime_instance_id":"local-serve"}`, key)
			var op registry.Operation
			if err := json.Unmarshal(call("POST", "/v1/machines", body, key, "", 202), &op); err != nil {
				t.Fatal(err)
			}
			op, err := db.GetOperation(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}
			var launch lifecycle.Create
			if err := json.Unmarshal(op.Request, &launch); err != nil || launch.MemoryForkProfile != want {
				t.Fatalf("local operation %s profile=%q want=%q: %v", op.ID, launch.MemoryForkProfile, want, err)
			}
			return op.ID
		}
		post("stock", "")
		local.cow = true
		cow := post("capable", rt.KernelCowProfile)
		local.cow = false
		if got := post("capable", rt.KernelCowProfile); got != cow {
			t.Fatalf("replayed %s instead of %s", got, cow)
		}
	})
	var worker workerView
	if err = json.Unmarshal(call("GET", "/v1/workers/worker-a", "", "", "", http.StatusOK), &worker); err != nil || !worker.Fresh || worker.Maintenance.Coverage != "known_only" {
		t.Fatalf("worker %+v: %v", worker, err)
	}
	t.Run("Kernel CoW placement keeps the requested profile", func(t *testing.T) {
		refused := call("POST", "/v1/machines", `{"name":"cow","template_id":"template","memory_fork_profile":"kernel_cow_anon_v1","placement":{"mode":"pinned","worker_id":"worker-a"}}`, "cow-unsupported", "", 409)
		if !strings.Contains(string(refused), "capability_unavailable") {
			t.Fatalf("missing Worker capability rejection: %s", refused)
		}
		var accepted registry.Operation
		placed := call("POST", "/v1/machines", `{"name":"cow","template_id":"template","memory_fork_profile":"kernel_cow_anon_v1","placement":{"mode":"auto"}}`, "cow-auto", "", 202)
		if err := json.Unmarshal(placed, &accepted); err != nil || accepted.WorkerID != "worker-b" {
			t.Fatalf("Kernel CoW owner %+v: %v", accepted, err)
		}
		machine, err := db.GetMachine(ctx, accepted.MachineID)
		if err != nil {
			t.Fatal(err)
		}
		var spec lifecycle.Create
		if err := json.Unmarshal(machine.Spec, &spec); err != nil || spec.MemoryForkProfile != rt.KernelCowProfile {
			t.Fatalf("accepted spec lost the RAM profile: %s: %v", machine.Spec, err)
		}
	})

	for _, tc := range []struct {
		name, worker, extra, want string
	}{
		{"auto-cow", "worker-b", "", rt.KernelCowProfile},
		{"auto-native", "worker-a", "", ""},
		{"native-override", "worker-b", `"memory_fork_profile":"native",`, "native"},
		{"spec-opt-out", "worker-b", `"spec":{"version":1,"memory_fork_profile":"native"},`, "native"},
		{"spec-auto", "worker-b", `"spec":{"version":1},`, rt.KernelCowProfile},
		{"auto-growth", "worker-b", `"live_compute_growth":true,`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"name":%q,"template_id":"template",%s"placement":{"mode":"pinned","worker_id":%q}}`, tc.name, tc.extra, tc.worker)
			var op registry.Operation
			if err := json.Unmarshal(call("POST", "/v1/machines", body, tc.name, "", 202), &op); err != nil {
				t.Fatal(err)
			}
			machine, err := db.GetMachine(ctx, op.MachineID)
			if err != nil {
				t.Fatal(err)
			}
			var launch lifecycle.Create
			if err := json.Unmarshal(machine.Spec, &launch); err != nil || launch.MemoryForkProfile != tc.want {
				t.Fatalf("launch profile=%q want=%q: %v", launch.MemoryForkProfile, tc.want, err)
			}
			spec, err := db.GetMachineSpec(ctx, op.MachineID)
			if err != nil || spec.Current.MemoryForkProfile != tc.want {
				t.Fatalf("machine spec profile=%q want=%q: %v", spec.Current.MemoryForkProfile, tc.want, err)
			}
		})
	}

	pinned := `{"name":"pinned","template_id":"template","start":true,"placement":{"mode":"pinned","worker_id":"worker-a"}}`
	if !strings.Contains(string(call("GET", "/v1/networks", "", "", "", 200)), "remote-only") {
		t.Fatal("remote network missing from catalog")
	}
	withNetwork := strings.Replace(pinned, `"start":true`, `"start":true,"network":{"mode":"native","network_id":"remote-only"}`, 1)
	call("POST", "/v1/machines", withNetwork, "network-missing", "", 409)
	call("PATCH", "/v1/workers/local-worker/maintenance", `{"mode":"cordoned","reason":"test"}`, "local-gate", `"1"`, 409)
	var op registry.Operation
	if err = json.Unmarshal(call("POST", "/v1/machines", pinned, "pin", "", 202), &op); err != nil || op.WorkerID != "worker-a" {
		t.Fatalf("pinned %+v: %v", op, err)
	}
	check, err := db.GetMachine(ctx, op.MachineID)
	if err != nil || check.WorkerID != op.WorkerID {
		t.Fatalf("machine owner %s: %v", check.WorkerID, err)
	}
	prepared, err := db.GetBinding(ctx, op.BindingID)
	if err != nil || prepared.MachineID != check.ID || prepared.WorkerID != op.WorkerID {
		t.Fatalf("accepted binding %+v: %v", prepared, err)
	}
	root, err := db.TemplateGeneration(ctx, prepared, digest)
	if err != nil || root != "root-worker-a" {
		t.Fatalf("root %q: %v", root, err)
	}
	var hold placement.Reservation
	if err = json.Unmarshal(call("GET", "/v1/operations/"+op.ID+"/placement", "", "", "", 200), &hold); err != nil || hold.WorkerID != op.WorkerID || hold.Phase != placement.Reserved {
		t.Fatalf("hold %+v: %v", hold, err)
	}
	rev := fmt.Sprintf(`"%d"`, worker.Revision)
	change := `{"mode":"cordoned","reason":"maintenance test"}`
	original := call("PATCH", "/v1/workers/worker-a/maintenance", change, "cordon", rev, 200)
	replay := call("PATCH", "/v1/workers/worker-a/maintenance", change, "cordon", rev, 200)
	if string(replay) != string(original) {
		t.Fatalf("maintenance replay differs: %s %s", original, replay)
	}
	var again registry.Operation
	if err = json.Unmarshal(call("POST", "/v1/machines", pinned, "pin", "", 202), &again); err != nil || again.ID != op.ID || again.WorkerID != op.WorkerID {
		t.Fatalf("pinned replay %+v: %v", again, err)
	}
	call("POST", "/v1/machines", strings.Replace(pinned, `"name":"pinned"`, `"name":"refused"`, 1), "cordoned-create", "", 409)
	var other registry.Operation
	if err = json.Unmarshal(call("POST", "/v1/machines", `{"name":"automatic","template_id":"template","start":true,"network":{"mode":"native","network_id":"remote-only"},"placement":{"mode":"auto"}}`, "auto", "", 202), &other); err != nil || other.WorkerID != "worker-b" {
		t.Fatalf("automatic %+v: %v", other, err)
	}
	var delegatedPeer auth.AttestedGuestContext
	t.Run("delegated create reserves the granted runtime", func(t *testing.T) {
		_, err := db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,worker_id,revision,binding_generation,desired_power,
			spec_json,idle_policy_json,keep_running) VALUES('m_source','guest','template','worker-a',1,1,'running','{}','{}',0);
			INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,worker_id,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state)
			VALUES('g-bind','m_source',1,'guest','current','ns','spec','worker-a','global-worker-a',?,'g-vm','g-inc',1,'running');
			UPDATE machines SET current_binding_id='g-bind' WHERE id='m_source'`, bundle)
		if err != nil {
			t.Fatal(err)
		}
		fixtureOwnsMachines(t, db, "m_source")
		peer := auth.AttestedGuestContext{MachineID: "m_source", BindingID: "g-bind", RuntimeInstanceID: "global-worker-a",
			RuntimeBundleID: bundle, RuntimeObjectID: "g-vm", IncarnationID: "g-inc", ExecutionEpoch: 1}
		delegatedPeer = peer
		grant, err := server.Auth.CreateGuestGrant(ctx, p, auth.GuestGrantSpec{SourceMachineID: peer.MachineID,
			Action: auth.GuestCreate, MaximumUses: 1, ExpiresAt: time.Now().Add(time.Minute),
			Limits: auth.GuestLimits{MaximumChildren: 1, MaximumMemoryMiB: 512, Create: &auth.GuestCreateProfile{
				TemplateID: "template", RuntimeInstanceID: "global-worker-b", CPUs: 1, MemoryMiB: 512, NetworkID: "remote-only"}}})
		if err != nil {
			t.Fatal(err)
		}
		secret, err := server.Auth.IssueGuestCredential(ctx, p, peer, grant, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/machines", strings.NewReader(`{"name":"guest-child"}`))
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		r.Header.Set("Idempotency-Key", "guest-placement")
		out := httptest.NewRecorder()
		if err := server.guestCreate(out, r, peer, secret); err != nil {
			t.Fatal(err)
		}
		var op registry.Operation
		if err := json.Unmarshal(out.Body.Bytes(), &op); err != nil || op.WorkerID != "worker-b" {
			t.Fatalf("delegated operation %+v: %v", op, err)
		}
		hold, err := db.GetPlacementReservation(ctx, op.ID)
		if err != nil || hold.WorkerID != op.WorkerID || hold.Phase != placement.Reserved || hold.Resources.MemoryMiB != 512 {
			t.Fatalf("delegated Worker reservation %+v: %v", hold, err)
		}
	})
	t.Run("warm Create transfers one precharged execution at full Worker capacity", func(t *testing.T) {
		profile := config.WarmPoolProfile{TemplateID: "template", RuntimeInstanceID: warmRoute.InstanceID, CPUCount: 1, MemoryMiB: 512}
		server.Config.WarmPool = []config.WarmPoolProfile{profile}
		warmSample.Sequence, warmSample.QueryNonce = 2, "warm-full"
		warmSample.Budget.Allocated = warmSample.Budget.Capacity
		warmSample.Budget.Allocated.HeavySlots = 0
		query := placement.Query{Nonce: warmSample.QueryNonce, StartedAt: time.Now(), CompletedAt: time.Now()}
		if err := db.RecordWorkerSample(ctx, warmSample, query); err != nil {
			t.Fatal(err)
		}
		slotFor := func(profile config.WarmPoolProfile) string {
			return lifecycle.WarmPoolPrefix(control.InstallationID, profile, warmRoute, digest)
		}
		slot := slotFor(profile)
		child := `{"fork":{"operation_id":"warm_stock","parameters":{"children":["dfwchild-stock"]}},"target":{"instance_id":"stock-vm"},
			"ready":{"operation_id":"stock-op","observation":{"execution":{"instance_id":"stock-vm","incarnation_id":"stock-inc",
				"execution_epoch":1,"host_boot_id":"retired-host"},"guest_identity":{"machine_id":"0123456789abcdef0123456789abcdef","hostname":"stock"}}}}`
		_, err := db.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,child_fork)
			VALUES(?,?,'{"parameters":{"disks":[{"generation_id":"root-worker-b"}]}}','stock-inc',?)`, slot, string(lifecycle.JSON(warmRoute)), child)
		if err != nil {
			t.Fatal(err)
		}
		body := `{"name":"warm-placed","template_id":"template","start":true,"placement":{"mode":"pinned","worker_id":"worker-b"}}`
		call("POST", "/v1/machines", body, "stale-boot", "", 409)
		_, err = db.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=json_set(child_fork,'$.ready.observation.execution.host_boot_id',?) WHERE name=?`,
			warmSample.Session.HostBootID, slot)
		if err != nil {
			t.Fatal(err)
		}
		explicit := strings.Replace(body, `"start":true`, `"start":true,"resources":{"cpu_count":2,"memory_mib":4096}`, 1)
		call("POST", "/v1/machines", explicit, "explicit-size-cannot-claim-smaller", "", 409)
		var actual registry.Operation
		if err := json.Unmarshal(call("POST", "/v1/machines", body, "warm-accept", "", 202), &actual); err != nil ||
			actual.State != registry.Dispatching || actual.RuntimeName != "dfwchild-stock" || actual.WorkerID != warmRoute.WorkerID {
			t.Fatalf("warm admission %+v: %v", actual, err)
		}
		var warmSpec lifecycle.Create
		machine, err := db.GetMachine(ctx, actual.MachineID)
		if err != nil || machine.CurrentBinding != nil {
			t.Fatalf("warm binding published too early: %+v, %v", machine.CurrentBinding, err)
		}
		accepted, err := db.GetOperation(ctx, actual.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range []json.RawMessage{machine.Spec, accepted.Request} {
			if err := json.Unmarshal(spec, &warmSpec); err != nil || warmSpec.MemoryForkProfile != "" ||
				warmSpec.Resources.CPUs != 1 || warmSpec.Resources.Memory != 512 {
				t.Fatalf("accepted spec does not match the ready native 1c0.5g slot: %s, %v", spec, err)
			}
		}
		actual = completeWarmFixture(t, db, actual.ID)
		binding, err := db.GetBinding(ctx, actual.BindingID)
		if err != nil || binding.Status != "current" || binding.IncarnationID != "stock-inc" || binding.RuntimeInstanceObjectID != "stock-vm" {
			t.Fatalf("different warm binding %+v: %v", binding, err)
		}
		if _, err := db.GetPlacementReservation(ctx, actual.ID); !errors.Is(err, registry.ErrNotFound) {
			t.Fatalf("already charged warm child gained a second reservation: %v", err)
		}
		var replayed registry.Operation
		if err := json.Unmarshal(call("POST", "/v1/machines", body, "warm-accept", "", 202), &replayed); err != nil || replayed.ID != actual.ID {
			t.Fatalf("warm replay %+v: %v", replayed, err)
		}
		call("POST", "/v1/machines", body, "warm-miss", "", 409)
		cowProfile := profile
		cowProfile.MemoryForkProfile = rt.KernelCowProfile
		server.Config.WarmPool = append(server.Config.WarmPool, cowProfile)
		cowChild := strings.NewReplacer("stock", "cow", "retired-host", warmSample.Session.HostBootID).Replace(child)
		if _, err := db.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,child_fork)
			SELECT ?,route_json,json_set(launch_json,'$.parameters.memory_fork_profile',?),'cow-inc',
				json_set(?,'$.selected_memory_fork_backend','kernel_cow') FROM warm_pool_slots WHERE name=?`,
			slotFor(cowProfile), rt.KernelCowProfile, cowChild, slot); err != nil {
			t.Fatal(err)
		}
		cowBody := strings.Replace(body, "warm-placed", "warm-cow", 1)
		nativeBody := strings.Replace(cowBody, `"start":true`, `"start":true,"memory_fork_profile":"native"`, 1)
		call("POST", "/v1/machines", nativeBody, "native-cannot-claim-cow", "", 409)
		var cowOp registry.Operation
		if err := json.Unmarshal(call("POST", "/v1/machines", cowBody, "warm-cow", "", 202), &cowOp); err != nil ||
			cowOp.State != registry.Dispatching || cowOp.RuntimeName != "dfwchild-cow" {
			t.Fatalf("warm CoW admission %+v: %v", cowOp, err)
		}
		cowMachine, err := db.GetMachine(ctx, cowOp.MachineID)
		if err != nil || json.Unmarshal(cowMachine.Spec, &warmSpec) != nil || warmSpec.MemoryForkProfile != rt.KernelCowProfile {
			t.Fatalf("warm CoW launch profile: %s, %v", cowMachine.Spec, err)
		}
		// Delegated Create uses the same stock and admission transaction.
		delegated := strings.NewReplacer("dfwchild-stock", "dfwchild-delegated", "stock-vm", "delegated-vm",
			"stock-inc", "delegated-inc", "retired-host", warmSample.Session.HostBootID).Replace(child)
		if _, err := db.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=?,ready_incarnation='delegated-inc' WHERE name=?`, delegated, slot); err != nil {
			t.Fatal(err)
		}
		grant, err := server.Auth.CreateGuestGrant(ctx, p, auth.GuestGrantSpec{SourceMachineID: delegatedPeer.MachineID,
			Action: auth.GuestCreate, MaximumUses: 1, ExpiresAt: time.Now().Add(time.Minute),
			Limits: auth.GuestLimits{MaximumChildren: 2, MaximumMemoryMiB: 1024, Create: &auth.GuestCreateProfile{
				TemplateID: "template", RuntimeInstanceID: warmRoute.InstanceID, CPUs: 1, MemoryMiB: 512}}})
		if err != nil {
			t.Fatal(err)
		}
		secret, err := server.Auth.IssueGuestCredential(ctx, p, delegatedPeer, grant, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/machines", strings.NewReader(`{"name":"delegated-warm"}`))
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		r.Header.Set("Idempotency-Key", "delegated-warm")
		out := httptest.NewRecorder()
		if err := server.guestCreate(out, r, delegatedPeer, secret); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(out.Body.Bytes(), &actual); err != nil || actual.State != registry.Dispatching ||
			actual.RuntimeName != "dfwchild-delegated" || actual.WorkerID != warmRoute.WorkerID {
			t.Fatalf("delegated warm acceptance %+v: %v", actual, err)
		}
		if _, err := db.GetPlacementReservation(ctx, actual.ID); !errors.Is(err, registry.ErrNotFound) {
			t.Fatalf("delegated warm acceptance gained a second reservation: %v", err)
		}

		// A default network is resolved separately for each placement candidate.
		network := rt.LaunchNetwork{NetworkID: "remote-only", Mode: rt.NativeNetwork, RouteDomainID: "worker-egress", CIDR: "10.24.0.0/24"}
		warmSample.Profiles[0].DefaultNetwork = network.NetworkID
		reportNetwork := func(domain string) {
			t.Helper()
			warmSample.Profiles[0].Networks[0].RouteDomainID = domain
			warmSample.Sequence++
			warmSample.QueryNonce = fmt.Sprintf("warm-network-%d", warmSample.Sequence)
			query := placement.Query{Nonce: warmSample.QueryNonce, StartedAt: time.Now(), CompletedAt: time.Now()}
			if err := db.RecordWorkerSample(ctx, warmSample, query); err != nil {
				t.Fatal(err)
			}
		}
		networkSlot := lifecycle.WarmPoolPrefixForNetwork(control.InstallationID, profile, warmRoute, digest, &network)
		networkChild := strings.NewReplacer("stock", "network", "retired-host", warmSample.Session.HostBootID).Replace(child)
		if _, err := db.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,child_fork)
			SELECT ?,route_json,json_set(launch_json,'$.parameters.network',json(?)),'network-inc',json_set(?,'$.network_published',json('true'))
			FROM warm_pool_slots WHERE name=?`, networkSlot, string(lifecycle.JSON(network)), networkChild, slot); err != nil {
			t.Fatal(err)
		}
		netBody := strings.Replace(body, "warm-placed", "warm-network", 1)
		reportNetwork("") // A pre-upgrade node cannot attest to the slot's route domain.
		call("POST", "/v1/machines", netBody, "incomplete-network", "", 409)
		reportNetwork(network.RouteDomainID)
		var netOp registry.Operation
		if err := json.Unmarshal(call("POST", "/v1/machines", netBody, "placed-default-network", "", 202), &netOp); err != nil ||
			netOp.State != registry.Dispatching || netOp.RuntimeName != "dfwchild-network" {
			t.Fatalf("default network warm claim: %+v %v", netOp, err)
		}
		netOp = completeWarmFixture(t, db, netOp.ID)
		var view machineView
		if err := json.Unmarshal(call("GET", "/v1/machines/"+netOp.MachineID, "", "", "", 200), &view); err != nil ||
			view.Network == nil || view.Network.NetworkID != network.NetworkID || view.Network.Mode != rt.NativeNetwork || view.Health.NetworkIdentity != "published" {
			t.Fatalf("claimed network %+v, health %+v: %v", view.Network, view.Health, err)
		}
	})
	var cordoned workerView
	if err := json.Unmarshal(call("GET", "/v1/workers/worker-a", "", "", "", 200), &cordoned); err != nil {
		t.Fatal(err)
	}
	revoke := `{"enrollment_generation":1,"reason":"scheduled rotation"}`
	call("POST", "/v1/workers/worker-a/enrollment/revoke", revoke, "revoke", fmt.Sprintf(`"%d"`, cordoned.Revision), 200)
	var revoked workerView
	if err := json.Unmarshal(call("GET", "/v1/workers/worker-a", "", "", "", 200), &revoked); err != nil || revoked.EnrollmentStatus != "revoked" || revoked.Fresh {
		t.Fatalf("revoked Worker %+v: %v", revoked, err)
	}
	if err := db.EnrollWorker(ctx, registry.WorkerEnrollment{WorkerID: "worker-a", Generation: 1, Authority: control.ControlEpoch, CertificateFingerprint: "pin-worker-a"}); err == nil {
		t.Fatal("revoked enrollment reopened by handshake")
	}

}

func completeWarmFixture(t *testing.T, db *registry.Store, id string) registry.Operation {
	t.Helper()
	ctx := t.Context()
	op, err := db.GetOperation(ctx, id)
	if err != nil || op.State != registry.Dispatching || op.Stage != "warm_organization_network" {
		t.Fatalf("expected reserved warm stock before the Worker reply: %s/%s, %v", op.State, op.Stage, err)
	}
	machine, err := db.GetMachine(ctx, op.MachineID)
	if err != nil || machine.CurrentBinding != nil {
		t.Fatalf("warm stock published before the Worker reply: %+v, %v", machine.CurrentBinding, err)
	}
	var proof struct {
		WarmAdmission registry.WarmAdmission `json:"warm_admission"`
	}
	if err := json.Unmarshal(op.Dispatch, &proof); err != nil {
		t.Fatal(err)
	}
	policy, err := db.MachineNetworkPolicy(ctx, op.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	proof.WarmAdmission.Native.InitialNetworkPolicy = policy.RuntimePolicy()
	proof.WarmAdmission.Observation.Native = &proof.WarmAdmission.Native
	initialEpoch := int64(0)
	proof.WarmAdmission.Observation.ExpectedExecutionEpoch = &initialEpoch
	if _, err := db.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Observing, Stage: "verify"}); err != nil {
		t.Fatal(err)
	}
	op, err = db.Transition(ctx, op.ID, registry.TransitionRequest{
		State: registry.Succeeded, Stage: "completed", PromoteBinding: true, Effect: registry.EffectApplied,
		Observation: &proof.WarmAdmission.Observation, Result: proof.WarmAdmission.Result,
	})
	if err != nil {
		t.Fatal(err)
	}
	return op
}
