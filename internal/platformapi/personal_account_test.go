package platformapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
)

func TestPersonalAccountConfigurationAndDeviceSSHBindings(t *testing.T) {
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	engine := lifecycle.New(db, rt.NewResolver(nil, nil), cfg)
	s := &Server{Engine: engine, Auth: auth.New(db), mux: http.NewServeMux()}
	s.personalAccountRoutes()
	s.publicCredentials()
	owner, err := s.Auth.Bootstrap(ctx, "fixture-owner", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, ownerToken, err := s.Auth.IssueTokenTx(ctx, tx, owner, "operator", owner.Scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, bearer, body, key, revision string, want int, dest any) {
		t.Helper()
		r := httptest.NewRequest(method, cfg.API.PublicOrigin+path, strings.NewReader(body))
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("If-Match", revision)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		if dest != nil {
			if err := json.Unmarshal(w.Body.Bytes(), dest); err != nil {
				t.Fatal(err)
			}
		}
	}
	var account struct {
		auth.Principal
		InstallationID string `json:"installation_id"`
		CanLinkSSHKey  bool   `json:"can_link_ssh_key"`
	}
	call("GET", "/v1/account", "", "", "", "", 401, nil)
	call("GET", "/v1/account", ownerToken, "", "", "", 200, &account)
	if account.ID != owner.ID || account.Username != owner.Username || account.InstallationID != control.InstallationID || account.CanLinkSSHKey || account.DeviceID != "" {
		t.Fatalf("unexpected account: %+v", account)
	}
	bundle := "sha256:" + strings.Repeat("b", 64)
	local := customsmolvm.Route{InstanceID: "local-system", Bundle: bundle}
	s.Config.Runtime.Custom = []customsmolvm.Route{local, {InstanceID: "missing-local"}}
	if err := db.RegisterRuntime(ctx, local.Key(), "/run/fixture.sock", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "template-fixture", Name: "Fixture", Version: 3, ImageDigest: "fixture-digest"}); err != nil {
		t.Fatal(err)
	}
	checkLocal := func(v accountConfig) {
		t.Helper()
		if v.DefaultZone != nil || v.DefaultTemplateID != nil || v.DefaultBootMode != rt.BootOCI || !v.RequiresTemplate || len(v.Templates) != 1 ||
			v.Templates[0].ID != "template-fixture" || v.Templates[0].Version != 3 || v.Templates[0].BootMode != rt.BootOCI ||
			!slices.Equal(v.Placement.LocalRuntimeIDs, []string{local.InstanceID}) || v.Placement.RuntimeProfilesPath != "/v1/runtime-profiles" {
			t.Fatalf("unexpected local account config: %+v", v)
		}
	}
	var cfgResult accountConfig
	call("GET", "/v1/account/config", ownerToken, "", "", "", 200, &cfgResult)
	checkLocal(cfgResult)
	if cfgResult.Placement.SystemMode != "explicit_runtime" || len(cfgResult.Placement.RemoteModes) != 0 {
		t.Fatalf("unexpected local placement config: %+v", cfgResult.Placement)
	}

	remote := rt.BundleRoute{WorkerID: "worker-fixture", InstanceID: "remote-system", LocalInstanceID: "serve-fixture", BundleID: bundle}
	s.Config.Nodes = []config.Node{{ID: remote.WorkerID, Routes: []config.NodeRoute{{Route: nodeproto.Route{
		RuntimeInstanceID: remote.InstanceID, LocalInstanceID: remote.LocalInstanceID, BundleDigest: bundle}}}}}
	if err := db.RegisterWorker(ctx, registry.Worker{ID: remote.WorkerID, Name: "Worker fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnrollWorker(ctx, registry.WorkerEnrollment{WorkerID: remote.WorkerID, Generation: 1, CertificateFingerprint: "fixture-pin", Authority: control.ControlEpoch}); err != nil {
		t.Fatal(err)
	}
	if err := db.RegisterRuntime(ctx, remote, "/run/remote.sock", json.RawMessage(`{"contracts":{"state_reader_id":"reader"}}`)); err != nil {
		t.Fatal(err)
	}
	sample := placement.Sample{WorkerID: remote.WorkerID, ControlEpoch: control.ControlEpoch, EnrollmentGeneration: 1,
		Sequence: 1, Source: placement.SourceWorkerBudget, QueryNonce: "account-worker-nonce", Reconciled: true,
		Session:  placement.Session{HostBootID: "host", BrokerSessionID: "broker", NodeSessionID: "node"},
		Pressure: &placement.Pressure{AvailableMemoryMiB: 2048, DiskFreeBytes: 8 << 30},
		Budget:   placement.Budget{Capacity: placement.Resources{VCPUs: 2, MemoryMiB: 2048, StorageBytes: 8 << 30, HeavySlots: 1}},
		Profiles: []placement.RuntimeProfile{{RuntimeInstanceID: remote.InstanceID, LocalInstanceID: remote.LocalInstanceID,
			BundleID: bundle, Ready: true, RuntimeProcessID: "serve", Reader: "reader", Architecture: "x86_64", Hypervisor: "kvm",
			Capabilities: []string{rt.SystemBootCapability}}}}
	if err := db.RecordWorkerSample(ctx, sample, placement.Query{Nonce: sample.QueryNonce, StartedAt: time.Now(), CompletedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	cfgResult = accountConfig{}
	call("GET", "/v1/account/config", ownerToken, "", "", "", 200, &cfgResult)
	checkLocal(cfgResult)
	if cfgResult.Placement.SystemMode != placement.Auto || !slices.Equal(cfgResult.Placement.RemoteModes, []string{placement.Auto, placement.Pinned}) {
		t.Fatalf("unexpected remote placement config: %+v", cfgResult.Placement)
	}
	ready := slices.IndexFunc(cfgResult.Placement.Workers, func(w registry.CreatePlacementStatus) bool { return w.WorkerID == remote.WorkerID })
	if ready < 0 || !slices.Equal(cfgResult.Placement.Workers[ready].SystemRoutes, []string{remote.InstanceID}) {
		t.Fatalf("configured sampled Worker missing from placement: %+v", cfgResult.Placement.Workers)
	}

	browserSecret, err := s.Auth.Session(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := s.Auth.AuthenticateSession(ctx, browserSecret)
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(n byte) auth.DeviceExchange {
		t.Helper()
		proof := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{n}, 32))
		digest := sha256.Sum256([]byte(proof))
		start, err := s.Auth.StartDeviceAuthorization(ctx, registry.DeviceMetadata{
			Label: fmt.Sprintf("Device-%d", n), Platform: "linux/amd64", ClientVersion: "test",
		}, hex.EncodeToString(digest[:]), auth.Principal{})
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := s.Auth.DecideDeviceAuthorizationTx(ctx, tx, browser, start.ID, start.UserCode, registry.DeviceApproved); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		out, err := s.Auth.ExchangeDeviceAuthorization(ctx, start.ID, proof)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	a, b := enroll(1), enroll(2)
	call("GET", "/v1/account", a.Credential, "", "", "", 200, &account)
	if account.ID != owner.ID || !account.CanLinkSSHKey || account.DeviceID != a.Device.ID {
		t.Fatalf("unexpected device account: %+v", account)
	}
	publicKey := func() string {
		t.Helper()
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, err := ssh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	}
	key1, key2 := publicKey(), publicKey()
	body := func(key string) string { return fmt.Sprintf(`{"public_key":%q}`, key) }
	const linkPath = "/v1/account/ssh-key"
	call("GET", linkPath, a.Credential, "", "", "", 404, nil)
	call("PUT", linkPath, ownerToken, body(key1), "no-device", "", 403, nil)
	call("PUT", linkPath, a.Credential, fmt.Sprintf(`{"public_key":%q,"device_id":%q}`, key1, b.Device.ID), "target-device", "", 400, nil)
	var first, repeated, secondDevice, legacy, replacement, bound accountSSHKey
	call("POST", "/v1/ssh-keys", ownerToken, body(key1), "legacy", "", 200, &legacy)
	call("PUT", linkPath, a.Credential, body(key1), "bind-a", "", 200, &first)
	originalRevision, err := s.DB.SSHKeyRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	call("PUT", linkPath, a.Credential, body(key1+" rotated-comment"), "repeat-key", "", 200, &repeated)
	afterRepeat, err := s.DB.SSHKeyRevision(ctx)
	if err != nil || first != repeated || afterRepeat != originalRevision || first.DeviceID != a.Device.ID {
		t.Fatalf("repeating a public key changed its binding: %+v %+v revisions %d %d error %v", first, repeated, originalRevision, afterRepeat, err)
	}
	call("PUT", linkPath, b.Credential, body(key1), "bind-a", "", 409, nil)
	call("PUT", linkPath, b.Credential, body(key1), "bind-b", "", 200, &secondDevice)
	call("PUT", linkPath, a.Credential, body(key2), "replace-a", "", 200, &replacement)
	afterReplace, err := s.DB.SSHKeyRevision(ctx)
	if err != nil || afterReplace <= afterRepeat {
		t.Fatalf("key replacement failed to advance reconciliation from %d: %d, %v", afterRepeat, afterReplace, err)
	}
	call("GET", linkPath, b.Credential, "", "", "", 200, &bound)
	if replacement.PublicKey != key2 || replacement.ReplacedID != first.ID || replacement.ID == first.ID || bound != secondDevice || secondDevice.ID == first.ID {
		t.Fatalf("replacement or independent bindings incorrect: %+v %+v %+v", replacement, bound, secondDevice)
	}
	var entries struct {
		Items []struct {
			ID       string `json:"id"`
			Material string `json:"public_material"`
			Revision int    `json:"revision"`
		} `json:"items"`
	}
	call("GET", "/v1/ssh-keys", ownerToken, "", "", "", 200, &entries)
	active := map[string]string{}
	for _, item := range entries.Items {
		if item.Revision == 1 {
			active[item.ID] = item.Material
		}
	}
	if len(active) != 3 || active[legacy.ID] != key1 || active[secondDevice.ID] != key1 || active[replacement.ID] != key2 {
		t.Fatalf("unexpected active conventional Guest keys: %+v", active)
	}
	call("DELETE", "/v1/ssh-keys/"+replacement.ID, ownerToken, "{}", "revoke-a", `"1"`, 200, nil)
	call("GET", linkPath, a.Credential, "", "", "", 404, nil)
	call("GET", linkPath, b.Credential, "", "", "", 200, &bound)
}
