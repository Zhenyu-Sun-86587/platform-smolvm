package platformapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
	"sandbox-platform/internal/templates"
)

func TestWarmPoolEndpoint(t *testing.T) {
	t.Run("networkless", func(t *testing.T) { testWarmPoolEndpoint(t, nil) })
	t.Run("native default", func(t *testing.T) {
		testWarmPoolEndpoint(t, &rt.LaunchNetwork{NetworkID: "pool", RouteDomainID: "egress", CIDR: "10.0.1.0/24", Mode: rt.NativeNetwork})
	})
}

func testWarmPoolEndpoint(t *testing.T, network *rt.LaunchNetwork) {
	ctx := context.Background()
	s, db, owner, token := newTestAPIServer(t)

	// Empty warm pool config returns an empty list with 200.
	req := httptest.NewRequest(http.MethodGet, "/v1/warm-pool", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/warm-pool empty = %d %s", w.Code, w.Body.String())
	}
	var emptyResp struct {
		Items []warmPoolStatus `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &emptyResp); err != nil || len(emptyResp.Items) != 0 {
		t.Fatalf("expected 0 warm pool items, got %+v err=%v", emptyResp, err)
	}

	// Register template + runtime bundle + runtime instance + warm pool profile + slot.
	tpl := registry.Template{
		ID:          "tpl_warm",
		Name:        "debian-system",
		Version:     1,
		ImageDigest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Spec:        json.RawMessage(`{"boot_mode":"system","managed_ssh":true}`),
	}
	if err := db.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	route := rt.BundleRoute{WorkerID: registry.LocalWorkerID, InstanceID: "serve-warm", LocalInstanceID: "serve-warm", BundleID: "bundle-warm"}
	if err := db.RegisterRuntime(ctx, route, "/run/serve-warm.sock", json.RawMessage(`{"contracts":{"state_reader_id":"reader"}}`)); err != nil {
		t.Fatal(err)
	}

	profile := config.WarmPoolProfile{
		TemplateID:        tpl.ID,
		RuntimeInstanceID: route.InstanceID,
		CPUCount:          2,
		MemoryMiB:         2048,
	}
	s.Config.WarmPool = []config.WarmPoolProfile{profile}

	var installation string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT installation_id FROM meta WHERE id=1`).Scan(&installation); err != nil {
		t.Fatal(err)
	}
	if network != nil {
		s.Config.Runtime.Custom = []customsmolvm.Route{{InstanceID: route.InstanceID, DefaultNetworkID: network.NetworkID,
			PrivateNetworks: []customsmolvm.PrivateNetwork{{ID: network.NetworkID, RouteDomainID: network.RouteDomainID, CIDR: network.CIDR}}}}
	}
	slot := lifecycle.WarmPoolPrefixForNetwork(installation, profile, route, tpl.ImageDigest, network)
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,claimed_operation,ready_proof)
		VALUES(?,?,?,?,?,?)`, slot, string(lifecycle.JSON(route)), string(lifecycle.JSON(rt.LaunchSubmission{Parameters: rt.LaunchParameters{Network: network}})), "inc-ready-1", "", `{"preparation_ms":1450}`); err != nil {
		t.Fatal(err)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/warm-pool", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/warm-pool populated = %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []warmPoolStatus `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "ready" || resp.Items[0].ReadySlots != 1 || resp.Items[0].TemplateName != "debian-system" {
		t.Fatalf("unexpected warm pool status: %+v", resp.Items)
	}
	if resp.Items[0].PreparationMS == nil || *resp.Items[0].PreparationMS != 1450 {
		t.Fatalf("expected preparation_ms=1450, got %+v", resp.Items[0].PreparationMS)
	}

	// Non-admin token cannot drain or warm the pool.
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, readerToken, err := s.Auth.IssueTokenTx(ctx, tx, owner, "warm-reader", auth.Scope{Access: auth.AccessRead}, nil)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/warm-pool/drain", bytes.NewBufferString(`{}`))
	req.Header.Set("Authorization", "Bearer "+readerToken)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin POST /v1/warm-pool/drain = %d %s, want 403", w.Code, w.Body.String())
	}

	// Admin drain marks unclaimed slot @draining and pauses profile.
	req = httptest.NewRequest(http.MethodPost, "/v1/warm-pool/drain", bytes.NewBufferString(`{"template_id":"tpl_warm","runtime_instance_id":"serve-warm"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /v1/warm-pool/drain = %d %s", w.Code, w.Body.String())
	}
	var actionResp struct {
		Items   []warmPoolStatus `json:"items"`
		Matched int              `json:"matched"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &actionResp); err != nil {
		t.Fatal(err)
	}
	if actionResp.Matched != 1 || len(actionResp.Items) != 1 || actionResp.Items[0].Status != "draining" || actionResp.Items[0].DrainingSlots != 1 || actionResp.Items[0].ReadySlots != 0 {
		t.Fatalf("unexpected drain response: %+v", actionResp)
	}
	if paused, err := s.IsWarmPoolPaused(ctx, db.ReadDB(), profile); err != nil || !paused {
		t.Fatalf("expected warm pool profile to be paused after drain")
	}

	// Once the worker retires the draining slot, paused status reports reclaimed (not warming).
	if _, err := db.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation='@retired' WHERE name=?`, slot); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/warm-pool", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/warm-pool reclaimed = %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "reclaimed" || resp.Items[0].WarmingSlots != 0 || resp.Items[0].DrainingSlots != 0 {
		t.Fatalf("expected reclaimed status with 0 slots, got %+v", resp.Items)
	}

	// Admin warm unpauses profile and moves status out of reclaimed.
	req = httptest.NewRequest(http.MethodPost, "/v1/warm-pool/warm", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /v1/warm-pool/warm = %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &actionResp); err != nil {
		t.Fatal(err)
	}
	if actionResp.Matched != 1 || len(actionResp.Items) != 1 || actionResp.Items[0].Status != "idle" {
		t.Fatalf("unexpected warm response: %+v", actionResp)
	}
	if paused, err := s.IsWarmPoolPaused(ctx, db.ReadDB(), profile); err != nil || paused {
		t.Fatalf("expected warm pool profile to be unpaused after warm")
	}
}

func TestPutWarmPoolConfig(t *testing.T) {
	s, db, owner, token := newTestAPIServer(t)
	ctx := t.Context()
	s.Config.API.PublicOrigin = "https://sandbox.test"
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f := m12StorageFixture{Server: s, t: t, epoch: ctl.ControlEpoch}
	tpl := registry.Template{ID: "debian", Name: "Debian", Version: 1, GuestRelease: rt.SystemBootProfile,
		ImageDigest: "sha256:" + strings.Repeat("1", 64), Spec: json.RawMessage(`{"boot_mode":"system","root_generation_id":"root","managed_ssh":true}`)}
	if err := db.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	if err := db.RegisterRuntime(ctx, rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}, "test-socket", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	const path = "/v1/warm-pool/config"
	const profiles = `{"profiles":[{"template_id":"debian","cpu_count":2,"memory_mib":2048,"target_ready":8},{"template_id":"debian","cpu_count":1,"memory_mib":512}]}`
	read := issueScopedToken(t, s, db, owner, "read", auth.Scope{Access: auth.AccessRead})
	f.request("PUT", path, profiles, "write", read, 1, 403, nil)
	for _, bad := range []string{`null`, `{}`, strings.Replace(profiles, `"target_ready":8`, `"target_ready":9`, 1), strings.Replace(profiles, `"target_ready":8`, `"target_ready":-1`, 1), strings.Replace(profiles, `"cpu_count":2`, `"cpu_count":0`, 1)} {
		f.request("PUT", path, bad, "invalid", token, 1, 400, nil)
	}
	var resp struct {
		Revision int64
		Profiles []config.WarmPoolTarget
	}
	f.request("PUT", path, profiles, "write", token, 1, 200, &resp)
	if resp.Revision != 2 || len(resp.Profiles) != 2 || resp.Profiles[0].RuntimeInstanceID != "serve" || resp.Profiles[0].TargetReady != 8 || resp.Profiles[1].TargetReady != 1 {
		t.Fatal(resp)
	}
	f.request("PUT", path, profiles, "write", token, 1, 200, nil)
	f.request("PUT", path, profiles, "stale", token, 1, 409, nil)
	s.Engine = lifecycle.New(db, rt.NewResolver(nil, nil), s.Config)
	var list struct {
		Revision int64
		Items    []warmPoolStatus
	}
	f.request("GET", "/v1/warm-pool", "", "", read, 0, 200, &list)
	if list.Revision != 2 || len(list.Items) != 2 || list.Items[0].TargetReady != 8 || list.Items[1].CPUCount != 1 {
		t.Fatal(list)
	}
	var action struct{ Matched int }
	profile := `{"profile":{"template_id":"debian","runtime_instance_id":"serve","cpu_count":2,"memory_mib":2048}}`
	f.request("POST", "/v1/warm-pool/drain", profile, "drain-one", token, 0, 200, &action)
	if action.Matched != 1 {
		t.Fatalf("drain matched %d profiles", action.Matched)
	}
	assertPaused := func(index int, want bool) {
		t.Helper()
		paused, err := s.IsWarmPoolPaused(ctx, db.ReadDB(), resp.Profiles[index].WarmPoolProfile)
		if err != nil || paused != want {
			t.Fatalf("profile %d paused=%t, want %t: %v", index, paused, want, err)
		}
	}
	assertPaused(0, true)
	assertPaused(1, false)
	f.request("PUT", path, strings.Replace(profiles, `"target_ready":8`, `"target_ready":0`, 1), "zero", token, 2, 200, nil)
	assertPaused(0, true)
	assertPaused(1, false)
	targets, _, err := s.WarmPoolTargets(ctx, db.ReadDB())
	if err != nil || len(targets) != 2 || targets[0].TargetReady != 0 {
		t.Fatal(targets, err)
	}
	f.request("PUT", path, `{"profiles":[]}`, "clear", token, 3, 200, nil)
	assertPaused(0, false)
	f.request("GET", "/v1/warm-pool", "", "", token, 0, 200, &list)
	if len(list.Items) != 0 || list.Revision != 4 {
		t.Fatal(list)
	}
}

func TestArchiveTemplatePreservesLineageAndRejectsNewCreates(t *testing.T) {
	s, db, owner, token := newTestAPIServer(t)
	ctx := t.Context()
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.Config.API.PublicOrigin = "https://sandbox.test"
	f := m12StorageFixture{Server: s, t: t, epoch: ctl.ControlEpoch}
	tpl := registry.Template{ID: "retire", Name: "Old", Version: 3, ImageDigest: "digest"}
	if err := db.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running) VALUES('m_kept','kept','retire',1,1,'stopped','{}','{}',0)`); err != nil {
		t.Fatal(err)
	}
	const path = "/v1/templates/retire"
	read := issueScopedToken(t, s, db, owner, "read", auth.Scope{Access: auth.AccessRead})
	f.request("DELETE", path, "{}", "read", read, 0, 403, nil)
	s.Config.WarmPool = []config.WarmPoolProfile{{TemplateID: tpl.ID}}
	f.request("DELETE", path, "{}", "inuse", token, 0, 409, nil)
	s.Config.WarmPool = nil
	f.request("DELETE", path, "{}", "archive", token, 0, 200, nil)
	f.request("DELETE", path, "{}", "archive", token, 0, 200, nil)
	if _, err := db.GetMachine(ctx, "m_kept"); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListTemplates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list {
		if item.ID == tpl.ID {
			t.Fatal("archived template listed")
		}
	}
	if _, err := db.GetTemplate(ctx, tpl.ID); err != nil {
		t.Fatal(err)
	}
	f.request("POST", "/v1/machines", `{"name":"new","template_id":"retire"}`, "create", token, 0, 404, nil)
	f.request("DELETE", "/v1/templates/absent", "{}", "absent", token, 0, 404, nil)
}

func TestWarmPoolAndCreateResolveSameSystemNetwork(t *testing.T) {
	s, db, _, _ := newTestAPIServer(t)
	ctx := t.Context()
	first := customsmolvm.PrivateNetwork{ID: "first", RouteDomainID: "egress-1", CIDR: "10.1.0.0/24"}
	second := customsmolvm.PrivateNetwork{ID: "second", RouteDomainID: "egress-2", CIDR: "10.2.0.0/24"}
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	for _, tc := range []struct {
		name, routeDefault, operatorID, mode, desktop string
		networks                                      []customsmolvm.PrivateNetwork
		want                                          *customsmolvm.PrivateNetwork
	}{
		{name: "networkless", networks: []customsmolvm.PrivateNetwork{first}},
		{name: "route default", routeDefault: first.ID, networks: []customsmolvm.PrivateNetwork{first}, want: &first},
		{name: "settings override", routeDefault: first.ID, operatorID: second.ID, networks: []customsmolvm.PrivateNetwork{first, second}, want: &second},
		{name: "fixed mode", routeDefault: first.ID, mode: rt.FixedInternalNetwork, networks: []customsmolvm.PrivateNetwork{first}, want: &first},
		{name: "desktop sole network", desktop: templates.DesktopComputerUse, networks: []customsmolvm.PrivateNetwork{second}, want: &second},
		{name: "desktop multiple networks", desktop: templates.DesktopSoftwareVNC, networks: []customsmolvm.PrivateNetwork{first, second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			boot := templates.Spec{BootMode: rt.BootSystem, DesktopProfile: tc.desktop}
			id := strings.ReplaceAll(tc.name, " ", "-")
			if err := db.EnsureTemplate(ctx, registry.Template{ID: id, Name: id, Version: 1, ImageDigest: "image", Spec: lifecycle.JSON(boot)}); err != nil {
				t.Fatal(err)
			}
			s.Config.Runtime.Custom = []customsmolvm.Route{{InstanceID: route.InstanceID, DefaultNetworkID: tc.routeDefault, PrivateNetworks: tc.networks}}
			tx, err := db.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, `UPDATE meta SET settings_json=json_object('default_network_id',?,'default_network_mode',?)`, tc.operatorID, tc.mode); err != nil {
				t.Fatal(err)
			}
			network, err := s.WarmPoolNetwork(ctx, tx, route, id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == nil {
				if network != nil {
					t.Fatalf("wanted networkless, got %+v", network)
				}
			} else {
				mode := tc.mode
				if mode == "" {
					mode = rt.NativeNetwork
				}
				want := rt.LaunchNetwork{NetworkID: tc.want.ID, Mode: mode, RouteDomainID: tc.want.RouteDomainID, CIDR: tc.want.CIDR}
				if network == nil || *network != want {
					t.Fatalf("warm default %+v, want %+v", network, want)
				}
			}
			raw, _, err := s.createDefaults(lifecycle.Create{TemplateID: id, RuntimeInstanceID: route.InstanceID}, boot, "", true, true)(ctx, tx)
			var create lifecycle.Create
			if err != nil || json.Unmarshal(raw, &create) != nil || string(lifecycle.JSON(create.Network)) != string(lifecycle.JSON(network)) {
				t.Fatalf("create %s, warm network %+v: %v", raw, network, err)
			}
		})
	}
}
