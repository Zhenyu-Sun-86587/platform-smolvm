package platformapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestIsBrowserPreviewNavigation(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		headers map[string]string
		want    bool
	}{
		{
			name:   "browser top-level document GET",
			method: http.MethodGet,
			headers: map[string]string{
				"Accept":          "text/html,application/xhtml+xml,*/*;q=0.8",
				"Sec-Fetch-Mode":  "navigate",
				"Sec-Fetch-Dest":  "document",
			},
			want: true,
		},
		{
			name:   "curl default",
			method: http.MethodGet,
			headers: map[string]string{
				"Accept": "*/*",
			},
			want: false,
		},
		{
			name:   "bearer API request",
			method: http.MethodGet,
			headers: map[string]string{
				"Authorization":  "Bearer tok_123",
				"Accept":         "text/html",
				"Sec-Fetch-Mode": "navigate",
				"Sec-Fetch-Dest": "document",
			},
			want: false,
		},
		{
			name:   "POST form or API",
			method: http.MethodPost,
			headers: map[string]string{
				"Accept":         "text/html",
				"Sec-Fetch-Mode": "navigate",
				"Sec-Fetch-Dest": "document",
			},
			want: false,
		},
		{
			name:   "websocket upgrade",
			method: http.MethodGet,
			headers: map[string]string{
				"Accept":         "text/html",
				"Sec-Fetch-Mode": "navigate",
				"Sec-Fetch-Dest": "document",
				"Upgrade":        "websocket",
			},
			want: false,
		},
		{
			name:   "fetch subresource",
			method: http.MethodGet,
			headers: map[string]string{
				"Accept":         "text/html",
				"Sec-Fetch-Mode": "cors",
				"Sec-Fetch-Dest": "empty",
			},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "https://m.preview.test/", nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			if got := isBrowserPreviewNavigation(req); got != tc.want {
				t.Fatalf("isBrowserPreviewNavigation() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestServeBrowserPreviewWake(t *testing.T) {
	ctx := context.Background()
	s, db, _, _ := newTestAPIServer(t)

	// Create a machine with a hibernated binding.
	if err := db.EnsureTemplate(ctx, registry.Template{
		ID:          "tpl_wake",
		Name:        "debian-wake",
		Version:     1,
		ImageDigest: "sha256:2222222222222222222222222222222222222222222222222222222222222222",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RegisterRuntime(ctx, rt.BundleRoute{InstanceID: "serve-wake", BundleID: "bundle-wake"}, "/run/serve-wake.sock",
		[]byte(`{"contracts":{"state_reader_id":"reader"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('m_wake','<demo-box>','tpl_wake',1,1,'hibernated','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,observed_state,power_state,runtime_instance_id,runtime_bundle_id)
		VALUES ('b_wake','m_wake',1,'m_wake','current','ns_wake','digest','hibernated','hibernated','serve-wake','bundle-wake');
		UPDATE machines SET current_binding_id='b_wake' WHERE id='m_wake';`); err != nil {
		t.Fatal(err)
	}

	// Pre-populate previewWakes so the unit test verifies the HTML response cleanly without spawning a real runtime wake.
	s.previewWakes.Store("m_wake", struct{}{})
	defer s.previewWakes.Delete("m_wake")

	principal := auth.Principal{ID: "admin", Scope: auth.Scope{Access: auth.AccessManage}}
	svc := service{ID: "svc_wake", MachineID: "m_wake", Protocol: "http", Revision: 1}

	// 1. Browser navigation on hibernated machine gets 503 waking HTML page with escaped name.
	req := httptest.NewRequest(http.MethodGet, "https://m_wake.apps.test/", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	w := httptest.NewRecorder()
	if !s.serveBrowserPreviewWake(w, req, principal, svc, ingressSettings{}, nil) {
		t.Fatalf("expected browser navigation to hibernated machine to serve waking page")
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	if w.Header().Get(previewWakingHeader) != "true" || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("missing wake headers: %v", w.Header())
	}
	body := w.Body.String()
	if !strings.Contains(body, "Waking machine &lt;demo-box&gt;…") {
		t.Fatalf("expected escaped machine name in waking HTML, got: %s", body)
	}

	// 2. Non-browser request (curl) returns false so normal transparent wake runs.
	curlReq := httptest.NewRequest(http.MethodGet, "https://m_wake.apps.test/", nil)
	curlReq.Header.Set("Accept", "*/*")
	w2 := httptest.NewRecorder()
	if s.serveBrowserPreviewWake(w2, curlReq, principal, svc, ingressSettings{}, nil) {
		t.Fatalf("expected curl request to skip browser waking HTML")
	}

	// 3. Running machine skips waking HTML even for browser navigation.
	if _, err := db.DB().ExecContext(ctx, `UPDATE runtime_bindings SET power_state=? WHERE id='b_wake'`, string(registry.PowerRunning)); err != nil {
		t.Fatal(err)
	}
	_ = rt.BootSystem
	w3 := httptest.NewRecorder()
	if s.serveBrowserPreviewWake(w3, req, principal, svc, ingressSettings{}, nil) {
		t.Fatalf("expected running machine to skip waking HTML")
	}
}
