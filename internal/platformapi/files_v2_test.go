package platformapi

import (
	"context"
	"crypto/sha256"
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
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestHTTPFileV2FileFailureEnvelope(t *testing.T) {
	for _, tc := range []struct {
		err            error
		status         int
		code, fileCode string
	}{
		{guestfiles.NewPathFailure("FILE_NOT_FOUND", rt.ErrNotFound, "missing"), 404, "NOT_FOUND", "FILE_NOT_FOUND"},
		{guestfiles.NewPathFailure("FILE_PERMISSION_DENIED", auth.ErrForbidden, "blocked"), 403, "PERMISSION_DENIED", "FILE_PERMISSION_DENIED"},
		{&lifecycle.Failure{Code: "FILE_NOT_DIRECTORY", Message: "expected a directory"}, 409, "FILE_NOT_DIRECTORY", "FILE_NOT_DIRECTORY"},
		{auth.ErrForbidden, 403, "PERMISSION_DENIED", ""},
		{registry.ErrNotFound, 404, "NOT_FOUND", ""},
		{savedFileError(&rt.Error{Code: "RESOURCE_LIMIT", Message: "saved file scratch budget exhausted"}), 429, "RESOURCE_LIMIT", ""},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/v1/machines/machine/files/v2/read?path=/test", nil)
		fail(w, r, tc.err)
		var result struct {
			Error struct {
				Code     string `json:"code"`
				FileCode string `json:"file_code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != tc.status ||
			result.Error.Code != tc.code || result.Error.FileCode != tc.fileCode {
			t.Fatalf("%v: got status %d body %s (decode: %v)", tc.err, w.Code, w.Body.String(), err)
		}
	}
}

func TestHTTPFileV2PinnedViewNeverWakes(t *testing.T) {
	for _, query := range []string{"view=saved", "view=live&view_id=capture"} {
		r := httptest.NewRequest(http.MethodGet, "/v1/machines/vm/files/v2/list?"+query, nil)
		authority := fileV2Authority{
			access: func(context.Context) (registry.Binding, func(), error) {
				t.Fatal("pinned read entered live Access")
				return registry.Binding{}, nil, nil
			},
		}
		err := new(Server).serveFileV2(httptest.NewRecorder(), r, fileV2Route{"GET", "/list", false}, authority)
		var capability *rt.CapabilityError
		if !errors.As(err, &capability) || capability.Status.ReasonCode != "SAVED_FILE_VIEW_UNSUPPORTED" {
			t.Fatalf("pinned read returned %v", err)
		}
	}
}

func TestHTTPFileV2LedgerCancelsAndReplaysOriginalIntent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := registry.Open(ctx, filepath.Join(t.TempDir(), "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	if err := store.RegisterRuntime(ctx, route, "/run/unit", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureTemplate(ctx, registry.Template{ID: "system", Name: "test", Version: 1, ImageDigest: "image", Spec: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('vm','test','system',3,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state)
		VALUES('bind','vm',1,'test','current','files','test','serve','bundle','managed','incarnation',1,'running');
		UPDATE machines SET current_binding_id='bind' WHERE id='vm'`); err != nil {
		t.Fatal(err)
	}
	owner, err := auth.New(store).Bootstrap(ctx, "owner", "files-test-password")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{Engine: lifecycle.New(store, nil, config.Defaults()), uploadSlots: make(chan struct{}, 1)}
	started := make(chan struct{})
	authority := fileV2Authority{
		principal: owner,
		check:     func(context.Context) error { return nil },
		access: func(ctx context.Context) (registry.Binding, func(), error) {
			close(started)
			<-ctx.Done()
			return registry.Binding{}, nil, ctx.Err()
		},
	}
	const requestedID = "test-file-release"
	transfer := func(method, url, body string) *http.Request {
		r := httptest.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
		r.SetPathValue("machine", "vm")
		r.SetPathValue("transfer", requestedID)
		r.Header.Set("Idempotency-Key", requestedID)
		r.Header.Set("If-Match", `"3"`)
		r.Header.Set("X-Content-SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte(body))))
		return r
	}
	read := func(w *httptest.ResponseRecorder) (result fileV2Transfer) {
		t.Helper()
		if w.Code != 200 {
			t.Fatalf("transfer response status %d: %s", w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.ID != requestedID {
			t.Fatalf("wrong transfer receipt: %+v (%v)", result, err)
		}
		return result
	}
	const writePath = "/v1/machines/vm/files/v2/write?path=/tmp/selected"
	endpoint := fileV2Route{"PUT", "/write", true}
	done := make(chan error, 1)
	first := httptest.NewRecorder()
	go func() {
		done <- server.serveFileV2(first, transfer(http.MethodPut, writePath, "intended"), endpoint, authority)
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("first request stopped before Access: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	const statusPath = "/v1/machines/vm/files/v2/transfers/" + requestedID
	query := httptest.NewRecorder()
	if err := server.observeFileV2(query, transfer(http.MethodDelete, statusPath, ""), authority); err != nil {
		t.Fatal(err)
	}
	active := read(query)
	if active.State != "running" || !active.CancelRequested || active.Size == nil || *active.Size != 8 {
		t.Fatalf("active receipt = %+v", active)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	terminal := read(first)
	if terminal.State != "cancelled" || terminal.Code != "FILE_CANCELLED" || terminal.SHA256 != active.SHA256 {
		t.Fatalf("terminal receipt = %+v", terminal)
	}
	replay := httptest.NewRecorder()
	if err := server.serveFileV2(replay, transfer(http.MethodPut, writePath, "intended"), endpoint, authority); err != nil {
		t.Fatal(err)
	}
	if got := read(replay); got.State != "cancelled" || got.SHA256 != terminal.SHA256 {
		t.Fatalf("replayed receipt = %+v", got)
	}
	err = server.serveFileV2(httptest.NewRecorder(), transfer(http.MethodPut, writePath, "different"), endpoint, authority)
	if !errors.Is(err, registry.ErrIdempotency) {
		t.Fatalf("different intent under original key = %v", err)
	}
}
