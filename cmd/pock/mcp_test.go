package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPWorkspaceProtocol(t *testing.T) {
	type reply = map[string]any

	writeJSON := func(w http.ResponseWriter, result reply) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(err)
		}
	}
	checkIntent := func(r *http.Request, key, revision string) {
		t.Helper()
		if r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("If-Control-Epoch") != "epoch" ||
			r.Header.Get("Idempotency-Key") != key || r.Header.Get("If-Match") != revision {
			t.Errorf("unexpected authorization, mutation intent or revision for %s %s", r.Method, r.URL.Path)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/control", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, reply{"control_epoch": "epoch"})
	})
	mux.HandleFunc("POST /v1/machines", func(w http.ResponseWriter, r *http.Request) {
		checkIntent(r, "create-key", "")
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, reply{"operation_id": "op_create", "state": "queued", "effect": "none"})
	})
	mux.HandleFunc("POST /v1/machines/vm_fixture/snapshots", func(w http.ResponseWriter, r *http.Request) {
		checkIntent(r, "snapshot-key", `"4"`)
		var input struct {
			Name               string `json:"name"`
			CaptureMode        string `json:"capture_mode"`
			Generation         int64  `json:"expected_generation"`
			ManagedAutomations bool   `json:"managed_automations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Name != "fixture" || input.CaptureMode != "vm" || input.Generation != 2 || !input.ManagedAutomations {
			t.Errorf("managed snapshot request = %+v, error = %v", input, err)
		}
		writeJSON(w, reply{"operation_id": "op_capture", "result": reply{"snapshot_id": "snap_fixture"}})
	})
	mux.HandleFunc("GET /v1/snapshots/snap_fixture", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, reply{"snapshot_id": "snap_fixture", "managed_automations": true, "captured_automations": 0})
	})
	mux.HandleFunc("POST /v1/restores", func(w http.ResponseWriter, r *http.Request) {
		var input map[string]any
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Errorf("decode fixed restore request: %v", err)
		}
		switch input["name"] {
		case "child":
			checkIntent(r, "restore-key", "")
			if input["snapshot_id"] != "snap_fixture" || len(input) != 2 {
				t.Errorf("fixed snapshot ID request = %+v", input)
			}
		case "named-child":
			checkIntent(r, "named-restore-key", "")
			if input["snapshot_name"] != "fixture" || input["snapshot_version"] != "fixed" || input["managed_automations"] != true || len(input) != 4 {
				t.Errorf("fixed snapshot version request = %+v", input)
			}
		default:
			t.Errorf("unexpected restore request %+v", input)
		}
		writeJSON(w, reply{"operation_id": "op_restore"})
	})
	mux.HandleFunc("GET /v1/operations/{op}/wait", func(w http.ResponseWriter, r *http.Request) {
		state, effect := "succeeded", "applied"
		switch r.PathValue("op") {
		case "op_partial":
			effect = "partial"
		case "op_running":
			<-r.Context().Done()
			return
		}
		writeJSON(w, reply{"operation_id": r.PathValue("op"), "state": state, "effect": effect, "machine_id": "vm_fixture"})
	})
	mux.HandleFunc("POST /v1/machines/vm_fixture/exec", func(w http.ResponseWriter, r *http.Request) {
		checkIntent(r, "exec-key", "")
		writeJSON(w, reply{"exec_id": "exec_fixture", "state": "running"})
	})
	mux.HandleFunc("GET /v1/execs/exec_fixture/output", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") != "7" || r.URL.Query().Get("limit") != "5" {
			t.Error("execution output cursor and limit were lost")
		}
		writeJSON(w, reply{"exec_id": "exec_fixture", "done": true, "exit_code": 17, "next": 12, "end": 12})
	})
	mux.HandleFunc("DELETE /v1/execs/exec_fixture", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Idempotency-Key") != "" {
			t.Error("termination should use the caller-owned execution identity")
		}
		writeJSON(w, reply{"exec_id": "exec_fixture", "done": true})
	})
	mux.HandleFunc("POST /v1/machines/vm_fixture/tasks", func(w http.ResponseWriter, r *http.Request) {
		checkIntent(r, "task-key", `"4"`)
		var spec struct {
			Generation int64 `json:"expected_generation"`
		}
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || spec.Generation != 2 {
			t.Errorf("task generation missing or invalid: %v", err)
		}
		writeJSON(w, reply{"operation_id": "op_task", "state": "succeeded", "result": reply{"task_id": "task_fixture"}})
	})
	mux.HandleFunc("GET /v1/tasks/task_fixture", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, reply{"id": "task_fixture", "state": "succeeded", "exit_code": 0})
	})
	mux.HandleFunc("GET /v1/tasks/task_fixture/output", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stream") != "stderr" || r.URL.Query().Get("offset") != "3" || r.URL.Query().Get("limit") != "4" {
			t.Error("task output stream, offset or limit was lost")
		}
		writeJSON(w, reply{"start": 3, "next": 7, "complete": true, "data_base64": "ZmlsZQ=="})
	})
	mux.HandleFunc("POST /v1/tasks/task_fixture/cancel", func(w http.ResponseWriter, r *http.Request) {
		checkIntent(r, "cancel-task-key", `"4"`)
		writeJSON(w, reply{"operation_id": "op_cancel_task", "state": "queued"})
	})
	mux.HandleFunc("GET /v1/machines/vm_fixture/files/list", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") != "prior" || r.URL.Query().Get("limit") != "1" {
			t.Error("file pagination was lost")
		}
		writeJSON(w, reply{"items": []reply{{"name": "fixture"}}, "next_cursor": "fixture"})
	})
	mux.HandleFunc("GET /v1/machines/vm_fixture/files", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "abcdef")
	})
	mux.HandleFunc("PUT /v1/machines/vm_fixture/files", func(w http.ResponseWriter, r *http.Request) {
		checkIntent(r, "file-key", `"4"`)
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != "fixture" || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("upload body or type differs: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"upload_id":"upload_fixture",`)
	})
	mux.HandleFunc("GET /v1/machines/vm_fixture/files/v2/list", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("view") != "saved" || q.Get("snapshot_name") != "fixture@fixed" || q.Get("path") != "/tmp" || q.Get("limit") != "1" {
			t.Errorf("saved list parameters = %v", q)
		}
		writeJSON(w, reply{"items": []reply{{"name": "fixture"}}, "view": reply{"view_id": "view_fixture"}})
	})
	mux.HandleFunc("GET /v1/machines/vm_fixture/files/v2/read", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("view_id") != "view_fixture" || q.Get("path_bytes") != "L2Qv/w==" || q.Get("offset") != "2" || q.Get("length") != "4" {
			t.Errorf("saved read parameters = %v", q)
		}
		_, _ = io.WriteString(w, "cdef")
	})
	mux.HandleFunc("GET /v1/agents/agent_fixture/events", func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Get("after_seq") != "11" || q.Get("limit") != "20" {
			t.Errorf("agent event cursor = %v", q)
		}
		writeJSON(w, reply{"items": []reply{{"seq": 12}}, "next_after_seq": 12})
	})
	mux.HandleFunc("POST /v1/machines/vm_fixture/automations/run", func(w http.ResponseWriter, r *http.Request) {
		checkIntent(r, "automation-key", `"4"`)
		var input reply
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["entry_path"] != "/root/fixture.run.ts" || input["expected_generation"] != float64(2) {
			t.Errorf("automation request = %v, error = %v", input, err)
		}
		w.Header().Set("Location", "/v1/automation-runs/arun_fixture")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "{")
	})
	mux.HandleFunc("GET /v1/automation-runs/arun_fixture/logs", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("generation") != "3" || q.Get("task_id") != "task_fixture" || q.Get("offset") != "5" || q.Get("limit") != "4" {
			t.Errorf("automation output cursor = %v", q)
		}
		writeJSON(w, reply{"next": 9, "complete": true})
	})
	mux.HandleFunc("GET /v1/system/metrics", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, reply{"scope": "worker", "availability": "unavailable", "platform": reply{}})
	})
	mux.HandleFunc("DELETE /v1/machines/vm_fixture", func(w http.ResponseWriter, r *http.Request) {
		checkIntent(r, "delete-key", `"4"`)
		var input struct {
			Generation int64 `json:"expected_generation"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Generation != 2 {
			t.Errorf("delete generation missing or invalid: %v", err)
		}
		writeJSON(w, reply{"operation_id": "op_delete", "state": "queued"})
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	origin, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &client{base: origin, http: upstream.Client(), token: "fixture"}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	serverWire, clientWire := mcp.NewInMemoryTransports()
	session, err := client.mcpServer().Connect(ctx, serverWire, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	caller, err := mcp.NewClient(&mcp.Implementation{Name: "contract-test", Version: "1"}, nil).Connect(ctx, clientWire, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	list, err := caller.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	wantNames := strings.Fields("apply_computer_action apply_file_operation_v2 cancel_operation cancel_task change_agent_session change_automation_job change_machine_spec change_power computer_screenshot create_machine delete_machine exec_guest file_transfer_v2 fork_batch fork_managed_sessions get_account_configuration get_agent_session get_automation_job get_automation_run get_control get_exec get_machine get_machine_migration get_operation get_snapshot_version get_system_usage get_task inspect_computer inspect_files_v2 inspect_machine_configuration list_agent_sessions list_automations list_execs list_files list_machine_backups list_machines list_tasks migrate_machine read_agent_events read_automation_output read_exec_output read_file read_file_v2 read_task_output restore_snapshot_version save_snapshot send_agent_message start_agent_session start_automation start_task terminate_exec wait_operation write_file write_file_v2")
	if !slices.Equal(names, wantNames) {
		t.Fatalf("registered tools %v, want %v", names, wantNames)
	}
	call := func(name string, arguments reply, wantError bool) reply {
		t.Helper()
		result, err := caller.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if result.IsError != wantError {
			t.Fatalf("%s error=%v, result=%+v", name, result.IsError, result)
		}
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var decoded reply
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	if got := call("get_control", reply{}, false)["control_epoch"]; got != "epoch" {
		t.Fatalf("control epoch = %v", got)
	}
	create := call("create_machine", reply{"control_epoch": "epoch", "idempotency_key": "create-key", "spec": reply{"name": "fixture"}}, false)
	if got := call("wait_operation", reply{"operation_id": create["operation_id"], "success": true}, false)["machine_id"]; got != "vm_fixture" {
		t.Fatalf("created machine = %v", got)
	}
	saved := call("save_snapshot", reply{"machine_id": "vm_fixture", "control_epoch": "epoch", "idempotency_key": "snapshot-key", "revision": 4, "binding_generation": 2, "name": "fixture", "managed_automations": true}, false)
	snapshotID := saved["result"].(map[string]any)["snapshot_id"]
	version := call("get_snapshot_version", reply{"snapshot_id": snapshotID}, false)
	if version["managed_automations"] != true || version["captured_automations"] != float64(0) {
		t.Fatalf("missing saved Automation policy: %v", version)
	}
	call("restore_snapshot_version", reply{"snapshot_id": snapshotID, "name": "child", "control_epoch": "epoch", "idempotency_key": "restore-key"}, false)
	call("restore_snapshot_version", reply{"snapshot_name": "fixture", "snapshot_version": "fixed", "managed_automations": true, "name": "named-child", "control_epoch": "epoch", "idempotency_key": "named-restore-key"}, false)
	listed := call("inspect_files_v2", reply{"machine_id": "vm_fixture", "method": "list", "view": "saved", "snapshot_name": "fixture@fixed", "path": "/tmp", "limit": 1}, false)
	savedFile := call("read_file_v2", reply{"machine_id": "vm_fixture", "view_id": listed["view"].(map[string]any)["view_id"], "path_bytes": "L2Qv/w==", "offset": 2, "length": 3}, false)
	if savedFile["source"] != "saved-v2" || savedFile["next_offset"] != float64(5) || savedFile["complete"] != false {
		t.Fatalf("saved file cursor = %v", savedFile)
	}
	if got := call("read_agent_events", reply{"session_id": "agent_fixture", "after_seq": 11}, false)["next_after_seq"]; got != float64(12) {
		t.Fatalf("agent event cursor = %v", got)
	}
	automation := call("start_automation", reply{"machine_id": "vm_fixture", "entry_path": "/root/fixture.run.ts", "revision": 4, "binding_generation": 2, "control_epoch": "epoch", "idempotency_key": "automation-key"}, true)
	if automation["run_id"] != "arun_fixture" || automation["intent"].(map[string]any)["idempotency_key"] != "automation-key" {
		t.Fatalf("automation recovery receipt = %v", automation)
	}
	call("read_automation_output", reply{"run_id": automation["run_id"], "generation": 3, "task_id": "task_fixture", "offset": 5, "limit": 4}, false)
	if got := call("get_system_usage", reply{}, false)["availability"]; got != "unavailable" {
		t.Fatalf("usage availability = %v", got)
	}
	partial := call("wait_operation", reply{"operation_id": "op_partial", "success": true}, true)
	if partial["operation"].(map[string]any)["effect"] != "partial" {
		t.Fatalf("partial receipt lost: %v", partial)
	}
	timeout := call("wait_operation", reply{"operation_id": "op_running", "timeout_ms": 10}, true)
	if timeout["error"].(map[string]any)["operation_id"] != "op_running" {
		t.Fatalf("wait timeout receipt lost: %v", timeout)
	}
	execution := call("exec_guest", reply{"machine_id": "vm_fixture", "control_epoch": "epoch", "idempotency_key": "exec-key", "argv": []string{"printf", "test"}}, false)["exec_id"]
	output := call("read_exec_output", reply{"exec_id": execution, "cursor": 7, "limit": 5}, false)
	if output["exit_code"] != float64(17) || output["next"] != float64(12) {
		t.Fatalf("execution output = %v", output)
	}
	call("terminate_exec", reply{"exec_id": execution}, false)
	task := call("start_task", reply{"machine_id": "vm_fixture", "control_epoch": "epoch", "idempotency_key": "task-key", "revision": 4, "binding_generation": 2, "spec": reply{"argv": []string{"printf", "test"}}}, false)
	taskID := task["result"].(map[string]any)["task_id"]
	call("get_task", reply{"task_id": taskID}, false)
	call("read_task_output", reply{"task_id": taskID, "stream": "stderr", "offset": 3, "limit": 4}, false)
	call("cancel_task", reply{"task_id": taskID, "control_epoch": "epoch", "idempotency_key": "cancel-task-key", "revision": 4, "grace_seconds": 0}, false)
	call("list_files", reply{"machine_id": "vm_fixture", "path": "/tmp", "cursor": "prior", "limit": 1}, false)
	file := call("read_file", reply{"machine_id": "vm_fixture", "path": "/tmp/fixture", "offset": 2, "length": 3}, false)
	if file["data_base64"] != "Y2Rl" || file["complete"] != false || file["next_offset"] != float64(5) {
		t.Fatalf("file range = %v", file)
	}
	unknown := call("write_file", reply{"machine_id": "vm_fixture", "path": "/tmp/fixture", "data_base64": "Zml4dHVyZQ==", "control_epoch": "epoch", "idempotency_key": "file-key", "revision": 4}, true)
	if unknown["intent"].(map[string]any)["idempotency_key"] != "file-key" {
		t.Fatalf("lost upload intent: %v", unknown)
	}
	cleanup := call("delete_machine", reply{"machine_id": "vm_fixture", "control_epoch": "epoch", "idempotency_key": "delete-key", "revision": 4, "binding_generation": 2}, false)
	call("wait_operation", reply{"operation_id": cleanup["operation_id"], "success": true}, false)
}
