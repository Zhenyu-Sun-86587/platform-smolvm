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
	mux.HandleFunc("GET /v1/operations/{op}", func(w http.ResponseWriter, r *http.Request) {
		state, effect := "succeeded", "applied"
		switch r.PathValue("op") {
		case "op_partial":
			effect = "partial"
		case "op_running":
			state, effect = "observing", "none"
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
	wantNames := strings.Fields("apply_file_operation_v2 cancel_operation cancel_task change_power create_machine delete_machine exec_guest file_transfer_v2 fork_batch get_control get_exec get_machine get_operation get_task inspect_files_v2 list_execs list_files list_machines list_tasks read_exec_output read_file read_file_v2 read_task_output start_task terminate_exec wait_operation write_file write_file_v2")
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
