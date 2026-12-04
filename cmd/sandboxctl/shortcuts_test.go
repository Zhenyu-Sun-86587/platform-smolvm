package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestShortcutRequests(t *testing.T) {
	const vm = `{"machine_id":"m_source","boot_mode":"system","power_state":"running","revision":4,"binding_generation":7}`
	const managed = `{"machine_id":"m_source","boot_mode":"oci","revision":4,"binding_generation":7}`
	const saved = "/v1/machines/m_source/snapshots"
	const rolled = "/v1/machines/m_source/rollback"
	tests := []struct {
		args, machine, path, body string
	}{
		{"fork demo child", vm, "/v1/machines/m_source/forks", `{"child_name":"child","expected_generation":7,"require_independent":true,"memory_fork_backend":"auto"}`},
		{"fork m_source stopped-child", strings.Replace(vm, `"running"`, `"stopped"`, 1), "/v1/machines/m_source/forks", `{"child_name":"stopped-child","expected_generation":7,"require_independent":true,"memory_fork_backend":"auto"}`},
		{"fork m_source hibernated-child --isolated", strings.Replace(vm, `"running"`, `"hibernated"`, 1), "/v1/machines/m_source/forks", `{"child_name":"hibernated-child","expected_generation":7,"require_independent":true,"memory_fork_backend":"auto","isolated":true}`},
		{"fork m_source child --count 2 --memory-fork-backend kernel_cow", vm, "/v1/machines/m_source/fork-batches", `{"children":[{"name":"child-1"},{"name":"child-2"}],"expected_generation":7,"require_independent":true,"memory_fork_backend":"kernel_cow"}`},
		{"fork m_source child --count 2", strings.Replace(vm, `"running"`, `"standby"`, 1), "/v1/machines/m_source/fork-batches", `{"children":[{"name":"child-1"},{"name":"child-2"}],"expected_generation":7,"require_independent":true,"memory_fork_backend":"auto"}`},
		{"snap save m_source point", vm, saved, `{"name":"point","expected_generation":7,"purpose":"clone","capture_mode":"vm"}`},
		{"snapshot save name:demo point --clean", vm, saved, `{"name":"point","expected_generation":7,"purpose":"clone","capture_mode":"managed_tasks"}`},
		{"snap save demo point --recovery", vm, saved, `{"name":"point","expected_generation":7,"purpose":"recovery","capture_mode":"managed_tasks"}`},
		{"snap save m_source point", managed, saved, `{"name":"point","expected_generation":7,"purpose":"clone","capture_mode":"managed_tasks"}`},
		{"rollback demo point", vm, rolled, `{"snapshot_id":"snap_fixed","expected_generation":7}`},
		{"rollback m_source point@snap_fixed", vm, rolled, `{"snapshot_id":"snap_fixed","expected_generation":7}`},
		{"rollback m_source snap_fixed", managed, rolled, `{"snapshot_id":"snap_fixed","expected_generation":7,"task_disposition":"cancel_captured","old_state_policy":"export_then_delete_on_paused"}`},
		{"machines create restored --from-snapshot snap_fixed", "", "/v1/restores", `{"name":"restored","snapshot_id":"snap_fixed"}`},
		{"machines new restored --from-snapshot name:snap_test", "", "/v1/restores", `{"name":"restored","from_snapshot":"snap_test"}`},
		{"machines create restored --from-snapshot point", "", "/v1/restores", `{"name":"restored","from_snapshot":"point"}`},
		{"machines create restored --from-snapshot point@snap_fixed", "", "/v1/restores", `{"name":"restored","from_snapshot":"point@snap_fixed"}`},
		{"agents branch m_source a_original op_fork --request-id rq_branch", vm, "/v1/machines/m_source/agents", `{"source_session_id":"a_original","fork_operation_id":"op_fork","request_id":"rq_branch","expected_generation":7}`},
	}
	for _, flag := range []string{"", " --cold-boot", " --cold-start"} {
		body := `{"name":"fresh","template_id":"tpl","runtime_instance_id":"deep","boot_mode":"system","start":true,"resources":{"cpu_count":2,"memory_mib":2048}`
		if flag != "" {
			body += `,"cold_start":true`
		}
		tests = append(tests, struct{ args, machine, path, body string }{
			"machines create fresh --template tpl --boot-mode system" + flag, "", "/v1/machines", body + "}",
		})
	}
	for _, tc := range tests {
		t.Run(tc.args, func(t *testing.T) {
			posts := make(chan []byte, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" && r.URL.Path == tc.path {
					if tc.machine != "" && r.Header.Get("If-Match") != `"4"` {
						t.Error("missing machine revision")
					}
					if r.Header.Get("If-Control-Epoch") != "epoch" || r.Header.Get("Idempotency-Key") == "" {
						t.Error("missing mutation intent")
					}
					b, _ := io.ReadAll(r.Body)
					posts <- b
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprint(w, `{"operation_id":"op_ok","state":"queued","effect":"none"}`)
					return
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/runtime-profiles":
					fmt.Fprint(w, `{"items":[{"runtime_instance_id":"deep","capabilities":{"boot.system":{"supported":true}}}]}`)
				case "GET /v1/control":
					fmt.Fprint(w, `{"control_epoch":"epoch"}`)
				case "GET /v1/machines":
					fmt.Fprint(w, `{"items":[{"name":"demo","machine_id":"m_source"}]}`)
				case "GET /v1/machines/m_source":
					fmt.Fprint(w, tc.machine)
				case "GET /v1/snapshot-names/point/versions":
					fmt.Fprint(w, `{"current_snapshot_id":"snap_fixed","items":[{"snapshot_id":"snap_fixed"}]}`)
				case "GET /v1/snapshots/snap_fixed":
					mode := "vm"
					if tc.machine == managed {
						mode = "managed_tasks"
					}
					fmt.Fprintf(w, `{"capture_mode":%q}`, mode)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			})
			jsonMode := tc.args != "rollback demo point"
			args := append([]string{"--no-wait", "--json=" + strconv.FormatBool(jsonMode)}, strings.Fields(tc.args)...)
			out, stderr, code := runCLI(t, handler, args, nil)
			if code != 0 || jsonMode && (!strings.Contains(out, "op_ok") || stderr != "") ||
				!jsonMode && (out != "Operation: request accepted\n" || !strings.Contains(stderr, "rescue StatePoint")) {
				t.Fatalf("exit=%d out=%q stderr=%q", code, out, stderr)
			}
			select {
			case b := <-posts:
				equalJSON(t, string(b), json.RawMessage(tc.body))
			default:
				t.Fatal("missing mutation")
			}
		})
	}
}

func TestShortcutRejectsInvalidInputBeforeMutation(t *testing.T) {
	for _, tc := range []struct{ args, message string }{
		{"fork m_source x --count 0", "between 1 and 20"},
		{"fork m_source x --count 21", "between 1 and 20"},
		{"fork m_source x --memory-fork-backend invalid", "--memory-fork-backend"},
		{"fork m_source x --count 20", "batch Fork requires a running or standby source. For a System machine, omit --count to fork one child"},
		{"snap save m_source b --clean --recovery", "group"},
		{"snap save m_source /", "snapshot name"},
		{"machines create child --size unknown", "unknown --size"},
		{"machines create child --from-snapshot b --template tpl", "group"},
		{"machines create child --from-snapshot b --cold-boot", "group"},
		{"machines create child --from-snapshot b --memory-mib 512", "group"},
		{"machines create child --from-snapshot point@", "snapshot ID"},
		{"rollback m_source staged", "no current version"},
		{"rollback m_source staged@snap_missing", "no version"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			_, stderr, code := runCLI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/machines/m_source":
					fmt.Fprint(w, `{"machine_id":"m_source","power_state":"stopped","revision":1,"binding_generation":1}`)
				case "GET /v1/snapshot-names/staged/versions":
					fmt.Fprint(w, `{"items":[]}`)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}), strings.Fields(tc.args), nil)
			if code == 0 || !strings.Contains(stderr, tc.message) {
				t.Fatalf("exit=%d stderr=%s", code, stderr)
			}
		})
	}
}

func TestAgentsWatchAndCommandSurface(t *testing.T) {
	root, _ := rootCommand()
	for _, alias := range []string{"agents", "snapshot"} {
		if !slices.Contains(root.ValidArgs, alias) {
			t.Fatalf("missing shell completion for %s", alias)
		}
	}
	for _, verb := range strings.Fields("harnesses run start send watch interrupt close runs branch") {
		primary, _, err := root.Find([]string{"agent", verb})
		alias, _, aliasErr := root.Find([]string{"agents", verb})
		if err != nil || aliasErr != nil || primary != alias || alias.Name() != verb {
			t.Fatalf("agents %s is missing", verb)
		}
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/a_one/events" {
			t.Error(r.URL)
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("after_seq") {
		case "4":
			fmt.Fprint(w, `{"items":[],"next_after_seq":4}`)
		case "5":
			fmt.Fprint(w, `{"items":[],"next_after_seq":5,"complete":true}`)
		default:
			t.Error(r.URL)
			http.NotFound(w, r)
		}
	})
	// An empty first page must keep the live observer attached.
	first := true
	out, stderr, code := runCLI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !first && r.URL.Query().Get("after_seq") == "4" {
			fmt.Fprint(w, `{"items":[{"seq":5,"type":"turn.finished"}],"next_after_seq":5}`)
			return
		}
		first = false
		handler.ServeHTTP(w, r)
	}), []string{"--json", "agents", "watch", "a_one", "--after-seq", "4"}, nil)
	if code != 0 || stderr != "" || !strings.Contains(out, "turn.finished") {
		t.Fatalf("exit=%d %q %q", code, out, stderr)
	}
}

func TestSnapshotSelectorCompletion(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/snapshots" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"items":[{"snapshot_id":"snap_1","snapshot_version":{"name":"point"}},{"snapshot_id":"snap_2","snapshot_version":{"name":"point"}},{"snapshot_id":"snap_3","snapshot_version":{"name":"snap_special"}}]}`)
	})
	for _, args := range [][]string{{"__complete", "rollback", "m_source", ""}, {"__complete", "machines", "create", "test", "--from-snapshot", ""}} {
		out, _, code := runCLI(t, handler, args, nil)
		for _, want := range []string{"point\n", "name:snap_special\n", "snap_1\tpoint\n", ":4\n"} {
			if code != 0 || !strings.Contains(out, want) {
				t.Fatalf("%v: missing %q, code=%d, output=%q", args, want, code, out)
			}
		}
		if strings.Count("\n"+out, "\npoint\n") != 1 {
			t.Fatalf("duplicated name in %q", out)
		}
	}
}
