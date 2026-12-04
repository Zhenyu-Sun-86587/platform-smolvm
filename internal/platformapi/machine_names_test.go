package platformapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sandbox-platform/internal/machinename"
	"sandbox-platform/internal/registry"
)

func TestSuggestedMachineNameChecksInventoryAndCreateStillDetectsConflict(t *testing.T) {
	s, db, _, token := newTestAPIServer(t)
	ctx := t.Context()
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "suggestion", Name: "suggestion", Version: 1, ImageDigest: "image"}); err != nil {
		t.Fatal(err)
	}
	for i := range machinename.Count {
		name := machinename.Pair([32]byte{}, i)
		if _, err := db.DB().ExecContext(ctx, "INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running) VALUES (?,?,'suggestion',1,0,'stopped','{}','{}',0)", "used-"+name, name); err != nil {
			t.Fatal(err)
		}
	}
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body, key string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s = %d %s, expected %d", method, path, w.Code, w.Body.String(), status)
		}
		return w
	}
	const path = "/v1/machines/suggest-name"
	var suggestion struct{ Name string }
	if err := json.Unmarshal(call(http.MethodGet, path, "", "", 200).Body.Bytes(), &suggestion); err != nil || !strings.HasSuffix(suggestion.Name, "-2") {
		t.Fatal(suggestion, err)
	}
	body, err := json.Marshal(map[string]any{"name": suggestion.Name, "template_id": "suggestion", "start": false})
	if err != nil {
		t.Fatal(err)
	}
	call(http.MethodPost, "/v1/machines", string(body), "claimed", 202)
	conflict := call(http.MethodPost, "/v1/machines", string(body), "late", 409)
	if !strings.Contains(conflict.Body.String(), "already in use") {
		t.Fatal(conflict.Body.String())
	}
}
