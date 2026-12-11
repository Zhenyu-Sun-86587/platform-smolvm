package main

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestM03HostBoundSecretsCLI(t *testing.T) {
	const trust = "/v1/machines/m_fixture/environment/host-bound-trust"
	check := func(args []string, expectedPath, expectedRevision, expectedBody string) {
		t.Helper()
		out, stderr, code := runCLI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "GET" && r.URL.Path == "/v1/control":
				_, _ = io.WriteString(w, `{"control_epoch":"m03-fixture"}`)
			case r.Method == "GET" && r.URL.Path == "/v1/environment":
				_, _ = io.WriteString(w, `{"revision":7,"items":[]}`)
			case r.Method == "GET" && r.URL.Path == trust:
				_, _ = io.WriteString(w, `{"status":"trust_required","machine_revision":18,"execution_epoch":4}`)
			case r.URL.Path == expectedPath:
				var payload, expected map[string]any
				if r.Header.Get("If-Match") != expectedRevision || r.Header.Get("If-Control-Epoch") != "m03-fixture" ||
					json.NewDecoder(r.Body).Decode(&payload) != nil || json.Unmarshal([]byte(expectedBody), &expected) != nil ||
					!reflect.DeepEqual(payload, expected) {
					t.Error("CLI sent incorrect Host-bound mutation")
				}
				_, _ = io.WriteString(w, `{"status":"ok"}`)
			default:
				t.Error("CLI requested an unexpected fixture route")
				w.WriteHeader(http.StatusNotFound)
			}
		}), args, strings.NewReader("fixture-secret"))
		if code != 0 || stderr != "" || !strings.Contains(out, "\"ok\"") || strings.Contains(out, "fixture-secret") {
			t.Fatal("CLI did not produce a redacted success response", code)
		}
	}
	const secret = "/v1/environment/secret/global/TOKEN"
	check([]string{"secrets", "set", "TOKEN"}, secret, `"7"`, `{"value":"fixture-secret","preserve_host_bound":true}`)
	check([]string{"secrets", "set", "TOKEN", "--host", "selected.example.test", "--replace-in", "url,headers"},
		secret, `"7"`, `{"value":"fixture-secret","domains":["selected.example.test"],"replace_in":["url","headers"],"preserve_host_bound":true}`)
	check([]string{"secrets", "set", "TOKEN", "--plain"}, secret, `"7"`, `{"value":"fixture-secret"}`)
	check([]string{"secrets", "host-bound-trust", "install", "m_fixture"}, trust, `"18"`, `{"install_ca":true,"expected_execution_epoch":4}`)
}
