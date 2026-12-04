package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Check the words on each line independently of tabwriter's column widths.
func checkDisplay(t *testing.T, got, want string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	if strings.Join(lines, "\n") != want {
		t.Fatalf("output:\n%s\nwant:\n%s", got, want)
	}
}

const humanMachine = `{"machine_id":"m_box","name":"box","power_state":"running","resources":{"cpu_count":1,"memory_mib":512},"memory_fork_profile":"kernel_cow_anon_v1","root_disk_bytes":10737418240,"template_id":"tpl","binding":{"runtime_instance_id":"deep"},"readiness_revision":9007199254740993,"desktop_url":"https://console.example.test/#/desktop/m_box"}`

func TestInventoryOutput(t *testing.T) {
	t.Setenv("SANDBOXCTL_CONFIG_DIR", t.TempDir())
	const empty = `{"items":[],"extra":42}`
	const machines = `{"items":[` + humanMachine + `,{"machine_id":"m_two","name":"other","power_state":"stopped","memory_fork_profile":"native","resources":{"cpu_count":4,"memory_mib":8192}},{"machine_id":"m_old"}],"next_cursor":"next"}`
	const snapshots = `{"items":[{"snapshot_id":"snap_a","label":"old","snapshot_version":{"name":"save"},"source_machine_id":"m_box","state":"ready","created_at":"2026-12-02T10:11:12Z"},{"snapshot_id":"snap_b","label":"legacy"}],"extra":42}`
	const disks = `{"items":[{"volume_id":"vol_data","name":"data","capacity_bytes":1610612736,"state":"available","attachments":[{"instance_id":"inst_box","state":"reserved"},{"instance_id":"inst_two","machine_id":"m_two","state":"attached"},{"instance_id":"inst_old","state":"detached"}]},{"volume_id":"vol_empty","name":"empty","capacity_bytes":512}],"extra":42}`
	for _, tc := range []struct{ command, path, response, human string }{
		{"ls", "machines", machines, "NAME STATE SIZE MEMORY ID\nbox running 1 vCPU · 0.5 GiB CoW m_box\nother stopped 4 vCPU · 8 GiB Native m_two\n— — — — m_old\nNext page: --cursor next"},
		{"machines list", "machines", empty, "No machines yet. Create one with: sandboxctl new"},
		{"list", "machines", empty, "No machines yet. Create one with: sandboxctl new"},
		{"machine show m_box", "machines/m_box", humanMachine, "Name: box\nID: m_box\nState: running\nSize: 1 vCPU · 0.5 GiB\nRoot Disk: 10 GiB\nMemory Mode: CoW\nTemplate: tpl\nRuntime: deep\nDesktop: https://console.example.test/#/desktop/m_box"},
		{"snap list m_box", "machines/m_box/snapshots", snapshots, "NAME MACHINE STATE CREATED ID\nsave m_box ready 2026-12-02T10:11:12Z snap_a\nlegacy — — — snap_b"},
		{"snapshots list", "snapshots", empty, "No snapshots yet."},
		{"disks list", "volumes", disks, "NAME SIZE ATTACHED TO STATE ID\ndata 1.5 GiB inst_box, m_two available vol_data\nempty 512 B — — vol_empty"},
		{"volumes list", "volumes", empty, "No disks yet."},
	} {
		t.Run(tc.command, func(t *testing.T) {
			args := strings.Fields(tc.command)
			list := tc.response != humanMachine
			if list {
				args = append(args, "--limit", "3", "--cursor", "old page")
			}
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/"+tc.path || list && (r.URL.Query().Get("cursor") != "old page" || r.URL.Query().Get("limit") != "3") {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				fmt.Fprint(w, tc.response)
			})
			out, stderr, code := runCLI(t, h, args, nil)
			if code != 0 || stderr != "" {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			checkDisplay(t, out, tc.human)
			if tc.command == "ls" && !strings.Contains(out, "running  ") {
				t.Errorf("unaligned table: %q", out)
			}
			out, stderr, code = runCLI(t, h, append(args, "--json"), nil)
			if out != tc.response+"\n" || code != 0 || stderr != "" {
				t.Fatalf("JSON exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestProfileOutput(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SANDBOXCTL_CONFIG_DIR", dir)
	dir = filepath.Join(dir, "profiles", "test")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ command, pin, user, server, tls, json string }{
		{"auth status", "", "not signed in", "—", "—", `{"profile":"test","saved":false,"cert_pinned":false}`},
		{"profile show", "", "owner", "https://test.local", "system", `{"device_id":"device","profile":"test","saved":true,"origin":"https://test.local","username":"owner","cert_pinned":false}`},
		{"auth status", strings.Repeat("ab", 32), "owner", "https://test.local", "pinned", `{"device_id":"device","profile":"test","saved":true,"origin":"https://test.local","username":"owner","cert_pinned":true}`},
	} {
		if tc.user == "owner" {
			p := localProfile{Origin: tc.server, Username: tc.user, Token: "secret", CertSHA256: tc.pin, deviceProfile: deviceProfile{DeviceID: "device"}}
			if err := writePrivateJSON(filepath.Join(dir, "profile.json"), p); err != nil {
				t.Fatal(err)
			}
		}
		args := append([]string{"--profile", "test"}, strings.Fields(tc.command)...)
		out, stderr, code := runCLI(t, nil, args, nil)
		if code != 0 || stderr != "" {
			t.Fatalf("exit=%d stderr=%q", code, stderr)
		}
		checkDisplay(t, out, fmt.Sprintf("Profile: test\nServer: %s (TLS: %s)\nSigned in as: %s", tc.server, tc.tls, tc.user))
		out, stderr, code = runCLI(t, nil, append(args, "--json"), nil)
		if out != tc.json+"\n" || code != 0 || stderr != "" {
			t.Fatalf("JSON exit=%d stdout=%q stderr=%q", code, out, stderr)
		}
	}
}

const acceptedReceipt = `{"operation_id":"op_test","state":"queued","control_epoch":"epoch"}`

func receiptHandler(t *testing.T, target, receipt string, wait bool) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/control":
			fmt.Fprint(w, `{"control_epoch":"epoch"}`)
		case "GET /v1/machines/m_box":
			fmt.Fprint(w, humanMachine)
		case target:
			w.WriteHeader(http.StatusAccepted)
			if !wait {
				fmt.Fprint(w, receipt)
				return
			}
			fmt.Fprint(w, acceptedReceipt)
		case "GET /v1/operations/op_test/wait":
			if !wait || r.URL.Query().Get("until") != "terminal" {
				t.Errorf("unexpected wait %s", r.URL)
			}
			fmt.Fprint(w, receipt)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}
}

func TestMachineMutationOutput(t *testing.T) {
	t.Setenv("SANDBOXCTL_CONFIG_DIR", t.TempDir())
	const created = `{"control_epoch":"epoch","operation_id":"op_test","state":"succeeded","machine_id":"m_new","effect":"applied","revision":9007199254740993}`
	const forked = `{"operation_id":"op_test","state":"succeeded","kind":"independent_fork","machine_id":"m_box","result":{"machine_id":"m_box","child_machine_id":"m_child","selected_memory_fork_backend":"kernel_cow"},"effect":"applied"}`
	const batch = `{"operation_id":"op_test","state":"succeeded","children":[{"ordinal":1,"machine_id":"m_b"},{"ordinal":0,"machine_id":"m_a"}],"result":{"selected_memory_fork_backend":"native"}}`
	for _, tc := range []struct{ command, target, receipt, out, stderr string }{
		{"machine create tiny --template tpl --boot-mode oci --size 1c0.5g --start=false", "POST /v1/machines", created, "✓ Created tiny (1 vCPU · 0.5 GiB · stopped)\n  ID: m_new\n  Connect: sandboxctl connect tiny\n", "Creating tiny…\n"},
		{"fork m_box child", "POST /v1/machines/m_box/forks", forked, "✓ Forked child from box (CoW)\n  ID: m_child\n  Connect: sandboxctl connect child\n", ""},
		{"machine fork m_box m_child", "POST /v1/machines/m_box/forks", `{"operation_id":"op_test","state":"succeeded","machine_id":"m_new","result":{"launch_path":"branch"}}`, "✓ Forked m_child from box (branch)\n  ID: m_new\n  Connect: sandboxctl connect name:m_child\n", ""},
		{"fork m_box box --count 2", "POST /v1/machines/m_box/fork-batches", batch, "✓ Forked box-1 from box (Native)\n  ID: m_a\n  Connect: sandboxctl connect box-1\n✓ Forked box-2 from box (Native)\n  ID: m_b\n  Connect: sandboxctl connect box-2\n", ""},
	} {
		t.Run(tc.command, func(t *testing.T) {
			args := strings.Fields(tc.command)
			h := receiptHandler(t, tc.target, tc.receipt, true)
			out, stderr, code := runCLI(t, h, args, nil)
			if out != tc.out || stderr != tc.stderr || code != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
			out, stderr, code = runCLI(t, h, append(args, "--json"), nil)
			if out != tc.receipt+"\n" || stderr != "" || code != 0 {
				t.Fatalf("JSON exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestPowerOutput(t *testing.T) {
	t.Setenv("SANDBOXCTL_CONFIG_DIR", t.TempDir())
	const applied = `{"operation_id":"op_1f58a8ca5db789c0156c119db7274617","state":"succeeded","effect":"applied","extra":42}`
	for action, want := range map[string]string{
		"start": "Started box", "stop": "Stopped box", "wake": "Woke box",
		"standby": "Put box in standby", "hibernate": "Hibernated box", "delete": "Deleted box",
	} {
		args := []string{"machine", action, "m_box"}
		target := "POST /v1/machines/m_box/" + action
		if action == "delete" {
			args, target = append(args, "--yes"), "DELETE /v1/machines/m_box"
		}
		h := receiptHandler(t, target, applied, false)
		out, stderr, code := runCLI(t, h, args, nil)
		if out != "✓ "+want+"\n" || stderr != "" || code != 0 {
			t.Fatalf("%s: exit=%d stdout=%q stderr=%q", action, code, out, stderr)
		}
		out, stderr, code = runCLI(t, h, append(args, "--json"), nil)
		if out != applied+"\n" || stderr != "" || code != 0 {
			t.Fatalf("%s JSON: exit=%d stdout=%q stderr=%q", action, code, out, stderr)
		}
	}
}

func TestPendingAndUnsuccessfulMachineOperations(t *testing.T) {
	args := []string{"machine", "stop", "m_box"}
	for _, tc := range []struct {
		receipt, flag, out, diagnostic string
		code                           int
	}{
		{acceptedReceipt, "--no-wait", "Stop box: request accepted\n", "", 0},
		{`{"operation_id":"op_test","state":"failed","effect":"none","error":{"code":"BUSY","message":"active tasks"}}`, "", "", "Stop box: failed: BUSY: active tasks\n", 1},
		{`{"operation_id":"op_test","state":"succeeded","effect":"partial"}`, "", "", "Stop box: partially completed\n", 0},
		{`{"operation_id":"op_test","state":"succeeded","effect":"unknown"}`, "--strict-result", "", "Stop box: result could not be confirmed\n", 1},
	} {
		h := receiptHandler(t, "POST /v1/machines/m_box/stop", tc.receipt, tc.flag != "--no-wait")
		command := args
		if tc.flag != "" {
			command = append(command, tc.flag)
		}
		out, stderr, code := runCLI(t, h, command, nil)
		if out != tc.out || stderr != tc.diagnostic || code != tc.code {
			t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
		}
		out, stderr, code = runCLI(t, h, append(command, "--json"), nil)
		if out != tc.receipt+"\n" || stderr != "" || code != tc.code {
			t.Fatalf("JSON exit=%d stdout=%q stderr=%q", code, out, stderr)
		}
	}
}

func TestOperationHistoryOutput(t *testing.T) {
	t.Setenv("SANDBOXCTL_CONFIG_DIR", t.TempDir())
	const id = "op_1f58a8ca5db789c0156c119db7274617"
	const receipt = `{"operation_id":"` + id + `","state":"succeeded","kind":"delete","machine_id":"m_box","machine_name":"brisk-brook","effect":"applied","updated_at":"2026-12-04T10:11:12Z","revision":9007199254740993}`
	const legacyReceipt = `{"operation_id":"op_legacy","state":"succeeded","kind":"delete","machine_id":"m_old","effect":"applied"}`
	for _, tc := range []struct{ command, path, response, human string }{
		{"operations list", "/v1/operations", `{"items":[` + receipt + `,` + legacyReceipt + `],"next_cursor":"` + id + `"}`, "ACTION MACHINE STATUS UPDATED\nDelete machine brisk-brook completed 2026-12-04T10:11:12Z\nDelete machine — completed —\nMore operations are available. Use --json to get the next page cursor."},
		{"operations get " + id, "/v1/operations/" + id, receipt, "Delete machine · brisk-brook: completed"},
		{"operations wait " + id, "/v1/operations/" + id + "/wait", receipt, "Delete machine · brisk-brook: completed"},
		{"operations get op_legacy", "/v1/operations/op_legacy", legacyReceipt, "Delete machine · old-machine: completed"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			var identityLookups atomic.Int32
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.response == legacyReceipt && r.Method == http.MethodGet && r.URL.Path == "/v1/machines/m_old" &&
					r.URL.Query().Get("view") == "identity" {
					identityLookups.Add(1)
					fmt.Fprint(w, `{"machine_id":"m_old","name":"old-machine"}`)
					return
				}
				if r.Method != http.MethodGet || r.URL.Path != tc.path {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				fmt.Fprint(w, tc.response)
			})
			args := strings.Fields(tc.command)
			out, stderr, code := runCLI(t, h, args, nil)
			if code != 0 || stderr != "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
			checkDisplay(t, out, tc.human)
			out, stderr, code = runCLI(t, h, append(args, "--json"), nil)
			if out != tc.response+"\n" || stderr != "" || code != 0 {
				t.Fatalf("JSON exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
			if tc.response == legacyReceipt && identityLookups.Load() != 1 {
				t.Fatalf("legacy identity lookups = %d, want 1", identityLookups.Load())
			}
		})
	}
}

func TestOperationErrorOutput(t *testing.T) {
	t.Setenv("SANDBOXCTL_CONFIG_DIR", t.TempDir())
	const id = "op_1f58a8ca5db789c0156c119db7274617"
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprintf(w, `{"error":{"code":"BUSY","message":"operation %s is still running","operation_id":%q}}`, id, id)
	})
	args := []string{"operations", "get", id}
	out, stderr, code := runCLI(t, h, args, nil)
	if code != 1 || out != "" || stderr != "BUSY: the original request is still running\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	out, stderr, code = runCLI(t, h, append(args, "--json"), nil)
	if code != 1 || out != "" || !strings.Contains(stderr, `"operation_id":"`+id+`"`) {
		t.Fatalf("JSON exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestOperationPlacementOutput(t *testing.T) {
	t.Setenv("SANDBOXCTL_CONFIG_DIR", t.TempDir())
	const id = "op_1f58a8ca5db789c0156c119db7274617"
	const reply = `{"operation_id":"` + id + `","worker_id":"worker-west","resources":{"storage_bytes":9007199254740993}}`
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/operations/"+id+"/placement" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, reply)
	})
	args := []string{"operations", "placement", id}
	out, stderr, code := runCLI(t, h, args, nil)
	if code != 0 || stderr != "" || strings.Contains(out, id) || !strings.Contains(out, "worker-west") || !strings.Contains(out, "9007199254740993") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	out, stderr, code = runCLI(t, h, append(args, "--json"), nil)
	if out != reply+"\n" || stderr != "" || code != 0 {
		t.Fatalf("JSON exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestCreateAndConnect(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SANDBOXCTL_CONFIG_DIR", dir)
	script := "#!/bin/sh\nfor last do :; done\necho \"connected to $last\"\ncat\nexit 17\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"new", "box", "-c", "--template", "tpl", "--boot-mode", "oci"},
		{"create", "box", "--connect", "--from-snapshot", "snap_base"},
	} {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method + " " + r.URL.Path {
			case "POST /v1/machines", "POST /v1/restores":
				var body struct {
					Start bool
					Name  string
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name != "box" || r.URL.Path == "/v1/machines" && !body.Start {
					t.Errorf("unexpected create request: %+v, %v", body, err)
				}
				fmt.Fprint(w, acceptedReceipt)
			case "GET /v1/operations/op_test/wait":
				fmt.Fprint(w, `{"operation_id":"op_test","state":"succeeded","effect":"applied","result":{"machine_id":"m_box"}}`)
			case "GET /v1/control":
				fmt.Fprint(w, `{"control_epoch":"epoch"}`)
			case "GET /v1/machines/m_box":
				fmt.Fprint(w, humanMachine)
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL)
				http.NotFound(w, r)
			}
		})
		out, stderr, code := runCLI(t, h, args, strings.NewReader("shell input\n"))
		size := "2 vCPU · 2 GiB"
		if args[0] == "create" {
			size = "1 vCPU · 0.5 GiB"
		}
		want := "✓ Created box (" + size + " · running)\n  ID: m_box\n  Connect: sandboxctl connect box\nconnected to m_box\nshell input\n"
		if code != 17 || stderr != "Creating box…\n" || out != want {
			t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
		}
	}
	for _, flag := range []string{"--no-wait", "--json", "--start=false", "--no-connect"} {
		out, stderr, code := runCLI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected %s", r.URL) }), []string{"new", "-c", flag}, nil)
		if code == 0 || out != "" || !strings.Contains(stderr, "--connect") {
			t.Fatalf("%s: exit=%d stdout=%q stderr=%q", flag, code, out, stderr)
		}
	}
}

func TestForceDeleteWaitsForStop(t *testing.T) {
	for _, tc := range []struct {
		command, stopState string
		wantDelete         bool
	}{
		{"machine delete box --force", "succeeded", true},
		{"rm -f m_box --json --no-wait --control-epoch epoch --idempotency-key original --generation 3 --revision 7", "succeeded", true},
		{"machine rm -f box", "failed", false},
	} {
		t.Run(tc.command, func(t *testing.T) {
			stopped, deleted := false, false
			var stopKey string
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/control":
					fmt.Fprint(w, `{"control_epoch":"epoch"}`)
				case "GET /v1/machines":
					if stopped {
						t.Error("resolved display name again after stop")
					}
					fmt.Fprint(w, `{"items":[{"machine_id":"m_box","name":"box"}]}`)
				case "GET /v1/machines/m_box":
					state, revision := "running", 7
					if stopped {
						state, revision = "stopped", 8
					}
					fmt.Fprintf(w, `{"machine_id":"m_box","name":"box","boot_mode":"system","power_state":%q,"revision":%d,"binding_generation":3}`, state, revision)
				case "POST /v1/machines/m_box/stop":
					stopKey = r.Header.Get("Idempotency-Key")
					if stopKey == "" || stopKey == "original" || r.Header.Get("If-Match") != `"7"` {
						t.Errorf("invalid stop guards %v", r.Header)
					}
					fmt.Fprint(w, `{"operation_id":"op_stop","state":"queued"}`)
				case "GET /v1/operations/op_stop/wait":
					stopped = tc.stopState == "succeeded"
					if stopKey == "" || r.URL.Query().Get("until") != "terminal" {
						t.Error("invalid stop wait")
					}
					fmt.Fprintf(w, `{"operation_id":"op_stop","state":%q,"effect":"%s"}`, tc.stopState, map[bool]string{true: "applied", false: "none"}[stopped])
				case "DELETE /v1/machines/m_box":
					var body map[string]int
					err := json.NewDecoder(r.Body).Decode(&body)
					key := r.Header.Get("Idempotency-Key")
					if !stopped || err != nil || body["expected_generation"] != 3 || r.Header.Get("If-Match") != `"8"` || key == "" || key == stopKey || strings.Contains(tc.command, "--idempotency-key") && key != "original" {
						t.Errorf("delete before stop or wrong guards: %v, %v", r.Header, body)
					}
					deleted = true
					fmt.Fprint(w, `{"operation_id":"op_delete","state":"succeeded","effect":"applied"}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			})
			out, stderr, code := runCLI(t, handler, strings.Fields(tc.command), nil)
			if deleted != tc.wantDelete || (code == 0) != tc.wantDelete || strings.Contains(tc.command, "--json") && !json.Valid([]byte(out)) {
				t.Fatalf("deleted=%v exit=%d stdout=%q stderr=%q", deleted, code, out, stderr)
			}
		})
	}
}
