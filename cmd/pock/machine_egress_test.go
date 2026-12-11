package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestMachineEgressCLIReplacesAllowlist(t *testing.T) {
	for _, destinations := range [][]string{{"api.example.test", "*.other.example.test", "203.0.113.0/24"}, {}} {
		t.Run(strings.Join(destinations, "-"), func(t *testing.T) {
			set := false
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/machines/m_test":
					fmt.Fprint(w, `{"machine_id":"m_test","name":"test","revision":4}`)
				case "GET /v1/control":
					fmt.Fprint(w, `{"control_epoch":"epoch"}`)
				case "PUT /v1/machines/m_test/egress-allowlist":
					var body struct {
						Entries []string `json:"entries"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Entries == nil ||
						!slices.Equal(body.Entries, destinations) || r.Header.Get("If-Match") != `"4"` {
						t.Errorf("wrong allowlist request: %v (%v)", body, err)
					}
					set = true
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprint(w, `{"operation_id":"op_egress","state":"queued"}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			})
			args := append([]string{"--json", "--no-wait", "machine", "egress", "set", "m_test"}, destinations...)
			out, stderr, code := runCLI(t, h, args, nil)
			if code != 0 || stderr != "" || !set || !strings.Contains(out, "op_egress") {
				t.Fatalf("set failed: exit %d, output %s, error %s", code, out, stderr)
			}
		})
	}
}
