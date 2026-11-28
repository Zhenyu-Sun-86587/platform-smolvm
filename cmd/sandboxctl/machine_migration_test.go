package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestMachineMigrationKeepsMutationIntent(t *testing.T) {
	for _, mode := range []string{"cold", "live"} {
		t.Run(mode, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/machines/m_target/migrations" ||
					r.Header.Get("If-Match") != `"4"` || r.Header.Get("If-Control-Epoch") != "epoch" ||
					r.Header.Get("Idempotency-Key") != "migration-intent" {
					t.Errorf("unexpected migration request: %s %s, headers=%v", r.Method, r.URL, r.Header)
				}
				var request struct {
					TargetWorkerID string `json:"target_worker_id"`
					Mode           string `json:"mode"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.TargetWorkerID != "worker_b" || request.Mode != mode {
					t.Errorf("unexpected migration payload: %+v (%v)", request, err)
				}
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, `{"operation_id":"op_migration","state":"queued","effect":"none"}`)
			})
			args := []string{"--json", "--no-wait", "--control-epoch", "epoch", "--idempotency-key", "migration-intent",
				"--revision", "4", "--generation", "7", "machines", "migrate", "m_target", "--to", "worker_b"}
			if mode == "live" {
				args = append(args, "--live")
			}
			out, stderr, code := runCLI(t, handler, args, nil)
			if code != 0 || stderr != "" || !strings.Contains(out, "op_migration") {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestMachineMigrationReadsOriginalJournal(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.EscapedPath() != "/v1/machines/m_target/migrations/op_migration" {
			t.Errorf("unexpected journal request: %s %s", r.Method, r.URL)
		}
		_, _ = io.WriteString(w, `{"migration_id":"op_migration","phase":"committed"}`)
	})
	out, stderr, code := runCLI(t, handler, []string{"--json", "machines", "migration", "m_target", "op_migration"}, nil)
	if code != 0 || stderr != "" || !strings.Contains(out, "committed") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}
