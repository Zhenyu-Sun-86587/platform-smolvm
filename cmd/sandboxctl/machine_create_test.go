package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestCreateSelectsTemplateAndSystemPlacement(t *testing.T) {
	const templates = `{"items":[{"template_id":"t_oci","version":12},{"template_id":"t_old","version":1,"spec":{"boot_mode":"system"}}],"next_cursor":"next page"}`
	const secondPage = `{"items":[{"template_id":"t_system","version":4,"spec":{"boot_mode":"system"}}]}`
	const local = `{"items":[{"runtime_instance_id":"official","worker_id":"oci-worker","capabilities":{"boot.system":{"status":"unsupported"}}},{"runtime_instance_id":"deep","worker_id":"local-worker","capabilities":{"boot.system":{"status":"supported"}}},{"runtime_instance_id":"another","capabilities":{"boot.system":{"supported":true}}}]}`
	const remote = `{"items":[{"runtime_instance_id":"deep-remote","worker_id":"worker-7","capabilities":{"boot.system":{"supported":true}}}]}`
	for _, tc := range []struct {
		command, preference, profiles, template, mode, runtime, placement string
		cpu, memory                                                       int
	}{
		{"new test", "system", local, "t_system", "system", "deep", "", 0, 0},
		{"new test --size 2c4g", "system", local, "t_system", "system", "deep", "", 2, 4096},
		{"machines create --template t_system --boot-mode system -- test", "", local, "t_system", "system", "deep", "", 0, 0},
		{"create --template t_system --size 4c8g", "", remote, "t_system", "system", "", "auto", 4, 8192},
		{"m new test --size 1c0.5g --cpu 3", "system", remote, "t_system", "system", "", "auto", 3, 512},
		{"new test --boot-mode system --size 1c1g --memory-mib 768", "", local, "t_system", "system", "deep", "", 1, 768},
		{"machine create test --template t_system --worker worker-9 --size 8c16g", "", "", "t_system", "system", "", "pinned", 8, 16384},
		{"new test --template t_old --runtime-instance chosen --size 4c4g", "", "", "t_old", "system", "chosen", "", 4, 4096},
		{"new test --template t_system --auto-placement", "", "", "t_system", "system", "", "auto", 0, 0},
		{"new test", "oci", "", "t_oci", "oci", "", "", 0, 0},
		{"create test", "system", `{"items":[]}`, "t_oci", "oci", "", "", 0, 0},
	} {
		t.Run(tc.command+"/"+tc.preference, func(t *testing.T) {
			posts := make(chan map[string]any, 1)
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/templates":
					if r.URL.Query().Get("cursor") == "next page" {
						fmt.Fprint(w, secondPage)
					} else {
						fmt.Fprint(w, templates)
					}
				case "GET /v1/system/settings":
					if tc.preference == "" {
						t.Error("unnecessary settings request")
					}
					fmt.Fprintf(w, `{"default_boot_mode":%q}`, tc.preference)
				case "GET /v1/runtime-profiles":
					if tc.profiles == "" {
						t.Error("unnecessary placement discovery")
					}
					if tc.profiles == remote && r.URL.Query().Get("cursor") == "" {
						fmt.Fprint(w, strings.TrimSuffix(local, "}")+`,"next_cursor":"workers"}`)
					} else {
						fmt.Fprint(w, tc.profiles)
					}
				case "GET /v1/control":
					fmt.Fprint(w, `{"control_epoch":"epoch"}`)
				case "POST /v1/machines":
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					posts <- body
					fmt.Fprint(w, `{"operation_id":"op_created","state":"queued"}`)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			})
			out, stderr, code := runCLI(t, h, append([]string{"--no-wait"}, strings.Fields(tc.command)...), nil)
			if code != 0 || !strings.Contains(out, ": request accepted\n") || strings.Contains(out, "op_created") {
				t.Fatalf("exit %d: %s %s", code, out, stderr)
			}
			body := <-posts
			if body["template_id"] != tc.template || body["boot_mode"] != tc.mode || body["start"] != true {
				t.Fatal(body)
			}
			name := body["name"].(string)
			if tc.command == "create --template t_system --size 4c8g" {
				if !regexp.MustCompile(`^[a-z]+-[a-z]+-[a-f0-9]{6}$`).MatchString(name) {
					t.Fatalf("generated name %q", name)
				}
			} else if name != "test" {
				t.Fatalf("name %q", name)
			}
			rt, _ := body["runtime_instance_id"].(string)
			placement, _ := body["placement"].(map[string]any)
			mode, _ := placement["mode"].(string)
			if rt != tc.runtime || mode != tc.placement || mode == "pinned" && placement["worker_id"] != "worker-9" {
				t.Fatal(body)
			}
			resources := body["resources"].(map[string]any)
			cpu, _ := resources["cpu_count"].(float64)
			memory, _ := resources["memory_mib"].(float64)
			if cpu != float64(tc.cpu) || memory != float64(tc.memory) ||
				(tc.mode == "system" && (resources["storage_gib"] != nil || resources["overlay_gib"] != nil)) {
				t.Fatal(resources)
			}
		})
	}
}

func TestSystemTemplateWithoutRuntimeStopsBeforeCreate(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/templates":
			fmt.Fprint(w, `{"items":[{"template_id":"t","spec":{"boot_mode":"system"}}]}`)
		case "GET /v1/system/settings":
			w.WriteHeader(http.StatusForbidden)
		case "GET /v1/control":
			fmt.Fprint(w, `{"default_boot_mode":"system"}`)
		case "GET /v1/runtime-profiles":
			fmt.Fprint(w, `{"items":[{"runtime_instance_id":"official"}]}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
	_, err, code := runCLI(t, h, []string{"new"}, nil)
	if code == 0 || !strings.Contains(err, "boot.system") {
		t.Fatalf("exit %d: %s", code, err)
	}
}

func TestCreateFromSnapshotSendsSpecAndExplicitIsolation(t *testing.T) {
	type restoreRequest struct {
		Snapshot string `json:"snapshot_id"`
		Name     string `json:"name"`
		Isolated *bool  `json:"isolated"`
		Spec     struct {
			Version  int               `json:"version"`
			Env      map[string]string `json:"env"`
			Networks []string          `json:"networks"`
		} `json:"spec"`
	}
	requests := make(chan restoreRequest, 1)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/control":
			fmt.Fprint(w, `{"control_epoch":"epoch"}`)
		case "POST /v1/restores":
			var body restoreRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			requests <- body
			fmt.Fprint(w, `{"operation_id":"op_restore","state":"queued"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	stdin := strings.NewReader("version: 1\nenv:\n  TASK: restore\nnetworks: []\n")
	out, stderr, code := runCLI(t, h, strings.Fields("--no-wait new restored --from-snapshot snap_base --spec - --isolated=false"), stdin)
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, stderr)
	}
	got := <-requests
	if got.Snapshot != "snap_base" || got.Name != "restored" || got.Isolated == nil || *got.Isolated ||
		got.Spec.Version != 1 || got.Spec.Env["TASK"] != "restore" || got.Spec.Networks == nil || len(got.Spec.Networks) != 0 {
		t.Fatalf("request = %+v", got)
	}
}

func TestUnnamedRestoreReplaysOriginalName(t *testing.T) {
	var names []string
	var intent string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/control":
			fmt.Fprint(w, `{"control_epoch":"original"}`)
		case "POST /v1/restores":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["snapshot_id"] != "snap_base" {
				t.Errorf("body %v, %v", body, err)
			}
			names = append(names, body["name"])
			key := r.Header.Get("Idempotency-Key")
			if intent == "" {
				intent = key
			} else if key != intent {
				t.Error("mutation key changed")
			}
			fmt.Fprint(w, `{"operation_id":"op_create","state":"queued"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
	args := []string{"new", "--from-snapshot", "snap_base", "--no-wait"}
	_, stderr, code := runCLI(t, h, args, nil)
	if code != 0 || intent == "" {
		t.Fatal(stderr)
	}
	_, stderr, code = runCLI(t, h, append(args, "--control-epoch", "original", "--idempotency-key", intent), nil)
	if code != 0 || len(names) != 2 || names[0] == "" || names[0] != names[1] {
		t.Fatalf("restore names %v, exit %d: %s", names, code, stderr)
	}
}

func TestCreateUsesOrganizationTeamDefault(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/control":
			fmt.Fprint(w, `{"control_epoch":"epoch","principal":{"organization_id":"org_live"}}`)
		case "GET /v1/organizations/org_live/team-default-snapshots":
			fmt.Fprint(w, `{"items":[{"team_id":"team_a","snapshot_name":"baseline"}]}`)
		case "POST /v1/machines":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["name"] != "dev" ||
				body["team_id"] != "team_a" || len(body) != 2 {
				t.Errorf("create from team: %v %v", body, err)
			}
			fmt.Fprint(w, `{"operation_id":"op_created","state":"queued"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	_, stderr, code := runCLI(t, handler, []string{"--no-wait", "new", "dev"}, nil)
	if code != 0 {
		t.Fatal(code, stderr)
	}
}
