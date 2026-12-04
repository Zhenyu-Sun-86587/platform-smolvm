package platformapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type egressTestRuntime struct {
	machineTokenTestRuntime
	mu       sync.Mutex
	policies map[string]rt.EgressAllowlist
}

func (r *egressTestRuntime) Observe(ctx context.Context, name string) (rt.Observation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.observe(ctx, name)
}

func (r *egressTestRuntime) observe(ctx context.Context, name string) (rt.Observation, error) {
	result, err := r.machineTokenTestRuntime.Observe(ctx, name)
	policy := r.policies[name]
	if policy.DenyAll {
		result.AllowedCIDRs = []string{}
	} else if len(policy.CIDRs) != 0 {
		result.AllowedCIDRs = policy.CIDRs
	}
	for _, host := range policy.Hosts {
		if !strings.HasPrefix(host, "*.") {
			host = "=" + host
		}
		result.AllowedHosts = append(result.AllowedHosts, host)
	}
	return result, err
}

func (r *egressTestRuntime) SetEgressAllowlist(ctx context.Context, name string, policy rt.EgressAllowlist) (rt.Observation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.policies[name] = policy
	return r.observe(ctx, name)
}

type egressTestWorker struct {
	machineTokenTestRuntime
	mu       sync.Mutex
	policies map[string]workerclient.EgressPolicy
}

func (*egressTestWorker) Admit(string) error { return nil }

func (r *egressTestWorker) GetEgressAllowlist(_ context.Context, ref workerclient.Execution) (workerclient.EgressPolicy, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	policy, known := r.policies[ref.InstanceID]
	if !known || ref.Epoch != 3 || ref.IncarnationID != ref.InstanceID+"-active" {
		return workerclient.EgressPolicy{}, &workerclient.Fault{Code: "E_STALE_EXECUTION", Message: "stale fixture binding"}
	}
	return policy, nil
}

func (r *egressTestWorker) ApplyEgressAllowlist(ctx context.Context, in workerclient.ApplyEgressRequest) (workerclient.EgressPolicy, error) {
	current, err := r.GetEgressAllowlist(ctx, in.Expected)
	if err != nil {
		return workerclient.EgressPolicy{}, err
	}
	if in.Policy.PolicyRevision <= current.PolicyRevision || in.Policy.Hosts == nil || in.Policy.CIDRs == nil {
		return workerclient.EgressPolicy{}, rt.ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.policies[in.Expected.InstanceID] = in.Policy
	return in.Policy, nil
}

func TestMachineEgressAllowlistRunsOnSelectedLiveBinding(t *testing.T) {
	t.Run("virtio", func(t *testing.T) { testMachineEgressAllowlist(t, false) })
	t.Run("managed", func(t *testing.T) { testMachineEgressAllowlist(t, true) })
}

func testMachineEgressAllowlist(t *testing.T, managed bool) {
	s, db, owner, token := newTestAPIServer(t)
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	rtFixture := &egressTestRuntime{policies: make(map[string]rt.EgressAllowlist)}
	workers := make(map[rt.BundleRoute]rt.Adapter)
	var route rt.BundleRoute
	if managed {
		route = rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
		workers[route] = &egressTestWorker{policies: map[string]workerclient.EgressPolicy{"left": {}, "right": {}}}
		if err := db.RegisterRuntime(ctx, route, "isolated-socket",
			json.RawMessage(`{"contracts":{"state_reader_id":"reader"},"guest":{"boot_profiles":["system-v1"]}}`)); err != nil {
			t.Fatal(err)
		}
	}
	extra := s.Engine.Extra
	s.Engine = lifecycle.New(db, rt.NewResolver(rtFixture, workers), s.Config)
	s.Engine.Extra = extra
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "template", Name: "test", Version: 1, ImageDigest: "fixture", Spec: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"left", "right"} {
		var execution workerclient.Execution
		if managed {
			execution = workerclient.Execution{InstanceID: name, IncarnationID: name + "-active", Epoch: 3}
		}
		if _, err := db.DB().ExecContext(ctx, `
			INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
			VALUES('m_'||?,?,'template',1,1,'running','{}','{}',0);
			INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,power_state,
				runtime_instance_id,runtime_bundle_id,runtime_instance_object_id,execution_epoch,incarnation_id)
			VALUES('b_'||?,'m_'||?,1,?,'current',?,'test','running',nullif(?,''),nullif(?,''),nullif(?,''),nullif(?,0),nullif(?,''));
			UPDATE machines SET current_binding_id='b_'||? WHERE id='m_'||?`,
			name, name, name, name, name, name, route.InstanceID, route.BundleID,
			execution.InstanceID, execution.Epoch, execution.IncarnationID, name, name); err != nil {
			t.Fatal(err)
		}
	}
	fixtureOwnsMachines(t, db, "m_left", "m_right")
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	readOnly := issueScopedToken(t, s, db, owner, "read", auth.Scope{Access: auth.AccessRead})
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		s.Engine.Run(ctx)
	}()
	defer func() { stop(); <-workerDone }()

	request := func(method, machine, bearer, payload, revision string, want int) []byte {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, method, s.Config.API.PublicOrigin+"/v1/machines/"+machine+"/egress-allowlist", strings.NewReader(payload))
		key, err := registry.NewID("egress_test_")
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("If-Match", revision)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d: %s", method, machine, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	replace := func(machine, payload, revision string) {
		t.Helper()
		var op registry.Operation
		if err := json.Unmarshal(request("PUT", machine, token, payload, revision, 202), &op); err != nil {
			t.Fatal(err)
		}
		err := db.Until(ctx, op.ID, func() (bool, error) {
			current, err := db.GetOperation(ctx, op.ID)
			if err == nil && current.Terminal() && current.State != registry.Succeeded {
				t.Fatalf("operation failed: %+v", current)
			}
			return err == nil && current.State == registry.Succeeded, err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(machine string, expected ...string) int64 {
		t.Helper()
		var state egressAllowlistView
		if err := json.Unmarshal(request("GET", machine, readOnly, "", "", 200), &state); err != nil ||
			!state.Available || !slices.Equal(expected, state.Entries) {
			t.Fatalf("machine %s: %+v (%v), expected %v", machine, state, err, expected)
		}
		return state.Revision
	}
	request("PUT", "m_left", readOnly, `{"entries":["none"]}`, `"1"`, 403)
	machineOnly := issueScopedToken(t, s, db, owner, "machine", auth.Scope{
		Access: auth.AccessMachine, MachineIDs: []string{"m_left"}, Actions: []string{auth.ActionExec},
	})
	request("PUT", "m_left", machineOnly, `{"entries":["none"]}`, `"1"`, 403)
	for _, invalid := range []string{"*.co.uk", "*.amazonaws.com", "10.0.0.1", "192.0.0.0/12", "127.0.0.1",
		"169.254.12.3", "224.0.0.0/24", "0.0.0.0/0", "2001:db8::8", "::ffff:203.0.113.8"} {
		request("PUT", "m_left", token, fmt.Sprintf(`{"entries":[%q]}`, invalid), `"1"`, 400)
	}
	replace("m_left", `{"entries":["none","bücher.de","*.example.test","203.0.113.8","203.0.114.5/24"]}`, `"1"`)
	check("m_left", "*.example.test", "203.0.113.8", "203.0.114.0/24", "xn--bcher-kva.de")
	check("m_right")
	replace("m_right", `{"entries":["none"]}`, `"1"`)
	check("m_right", "none")
	current := check("m_left", "*.example.test", "203.0.113.8", "203.0.114.0/24", "xn--bcher-kva.de")
	request("PUT", "m_left", token, `{"entries":[]}`, `"1"`, 409)
	replace("m_left", `{"entries":[]}`, fmt.Sprintf("\"%d\"", current))
	check("m_left")
	check("m_right", "none")
}
