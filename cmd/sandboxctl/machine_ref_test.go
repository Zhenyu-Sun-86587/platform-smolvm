package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSSHResolvesMachineTarget(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nfor arg do last=$arg; done\nprintf '%s' \"$last\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		ref, name, secondPage, wantErr string
	}{
		{ref: "cloudy-shore", name: "cloudy-shore", secondPage: `[{"machine_id":"m_exact","name":"cloudy-shore"}]`},
		{ref: "m_exact"},
		{ref: "name:m_test", name: "m_test", secondPage: `[{"machine_id":"m_exact","name":"m_test"}]`},
		{ref: "CLOUDY-SHORE", name: "CLOUDY-SHORE", secondPage: "[]", wantErr: "was not found"},
		{ref: "cloudy-shore", name: "cloudy-shore", secondPage: `[{"machine_id":"m_second","name":"cloudy-shore"}]`, wantErr: `ambiguous (matches "m_exact" and "m_second")`},
	} {
		t.Run(tc.ref+tc.wantErr, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/machines":
					if tc.name == "" || r.URL.Query().Get("view") != "identity" || r.URL.Query().Get("ref") != tc.name {
						t.Errorf("unexpected lookup %s", r.URL)
					}
					switch r.URL.Query().Get("cursor") {
					case "":
						// Older servers return full inventory including unrelated capability shapes.
						fmt.Fprint(w, `{"items":[{"machine_id":"m_similar","name":"cloudy-shore-2","capabilities":{"custom":{"constraints":["a","b"]}}},{"machine_id":"m_exact","name":"cloudy-shore"}],"next_cursor":"next"}`)
					case "next":
						fmt.Fprintf(w, `{"items":%s}`, tc.secondPage)
					default:
						t.Error(r.URL)
					}
				case "/v1/machines/m_exact":
					if tc.wantErr != "" || r.URL.Query().Get("view") != "ssh" {
						t.Errorf("unexpected SSH discovery %s", r.URL)
					}
					fmt.Fprint(w, `{"machine_id":"m_exact","capabilities":{"unrelated":{"constraints":["other"]}}}`)
				default:
					t.Error(r.URL)
					http.NotFound(w, r)
				}
			})
			out, stderr, code := runCLI(t, handler, []string{"ssh", tc.ref}, nil)
			if tc.wantErr != "" {
				if code == 0 || out != "" || !strings.Contains(stderr, tc.wantErr) {
					t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
				}
			} else if code != 0 || out != "m_exact" || stderr != "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestMachineCommandsResolveBareName(t *testing.T) {
	for _, tc := range []struct {
		command, target, reply string
	}{
		{"exec cloudy-shore -- true", "POST /v1/machines/m_exact/exec", `{"exec_id":"e_ok"}`},
		{"machines stop cloudy-shore", "POST /v1/machines/m_exact/stop", `{"operation_id":"op_ok"}`},
		{"machines start cloudy-shore", "POST /v1/machines/m_exact/start", `{"operation_id":"op_ok"}`},
		{"machines wake cloudy-shore", "POST /v1/machines/m_exact/wake", `{"operation_id":"op_ok"}`},
		{"machines delete cloudy-shore --yes", "DELETE /v1/machines/m_exact", `{"operation_id":"op_ok"}`},
	} {
		t.Run(tc.command, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/machines":
					fmt.Fprint(w, `{"items":[{"machine_id":"m_exact","name":"cloudy-shore"}]}`)
				case "GET /v1/machines/m_exact":
					fmt.Fprint(w, `{"machine_id":"m_exact","binding_generation":7,"revision":4}`)
				case "GET /v1/control":
					fmt.Fprint(w, `{"control_epoch":"epoch"}`)
				case tc.target:
					if r.Header.Get("If-Match") != `"4"` {
						t.Error("missing machine revision guard")
					}
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprint(w, tc.reply)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			})
			out, stderr, code := runCLI(t, handler, append([]string{"--no-wait"}, strings.Fields(tc.command)...), nil)
			want := "cloudy-shore: request accepted\n"
			if strings.HasPrefix(tc.command, "exec ") {
				want = "e_ok"
			}
			if code != 0 || !strings.Contains(out, want) || strings.Contains(out, "op_ok") || stderr != "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestSSHConfigUsesNameAndPinsID(t *testing.T) {
	out, stderr, code := runCLI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/machines" {
			t.Error(r.URL)
		}
		fmt.Fprint(w, `{"items":[{"machine_id":"m_exact","name":"cloudy-shore"}]}`)
	}), []string{"ssh-config", "cloudy-shore"}, nil)
	if code != 0 || stderr != "" || !strings.HasPrefix(out, "Host cloudy-shore.sandbox sandbox-m_exact\n") ||
		!strings.Contains(out, "HostKeyAlias sandbox-m_exact\n") || !strings.Contains(out, "ssh-proxy --machine m_exact\n") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestGuardedMachineNameCannotRetargetMutation(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/machines/cloudy-shore" || r.URL.Query().Get("view") != "identity" {
			t.Errorf("guarded replay attempted %s %s", r.Method, r.URL)
		}
		http.NotFound(w, r)
	})
	out, stderr, code := runCLI(t, handler, []string{"--revision", "4", "machines", "stop", "cloudy-shore"}, nil)
	if code == 0 || out != "" || !strings.Contains(stderr, "original machine ID") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}
