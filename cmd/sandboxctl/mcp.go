package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"sandbox-platform/internal/buildinfo"
)

type mcpWriteIntent struct {
	ControlEpoch   string `json:"control_epoch" jsonschema:"Current epoch from get_control"`
	IdempotencyKey string `json:"idempotency_key" jsonschema:"Keep this key unchanged when retrying the same request"`
}

type mcpMachineIntent struct {
	mcpWriteIntent
	MachineID  string `json:"machine_id"`
	Revision   int64  `json:"revision" jsonschema:"Current machine revision"`
	Generation int64  `json:"binding_generation" jsonschema:"Expected machine binding generation"`
}

type mcpResult = map[string]any

const (
	mcpMaxResult     = 4 << 20
	mcpFileWindow    = 1 << 20
	mcpMaxFileOffset = 16 << 20
)

type mcpMachineID struct {
	MachineID string `json:"machine_id"`
}

type mcpOperationID struct {
	OperationID string `json:"operation_id"`
}

type mcpTaskID struct {
	TaskID string `json:"task_id"`
}

type mcpExecID struct {
	ExecID string `json:"exec_id"`
}

type mcpPage struct {
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Page size from 1 to 500 (default 100)"`
}

func (p mcpPage) query() (url.Values, error) {
	if p.Limit < 0 || p.Limit > 500 {
		return nil, errors.New("provide a page limit between 1 and 500")
	}
	q := url.Values{"cursor": {p.Cursor}}
	if p.Limit != 0 {
		q.Set("limit", strconv.Itoa(p.Limit))
	}
	return q, nil
}

func (c *client) mcpCommand() *cobra.Command {
	return sub("mcp", "Serve Sandbox Platform tools over Model Context Protocol stdio", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		if err := c.setup(); err != nil {
			return err
		}
		return c.mcpServer().Run(cmd.Context(), &mcp.StdioTransport{})
	})
}

func (c *client) mcpServer() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "sandbox-platform", Version: buildinfo.Version}, nil)
	c.registerMCPReadTools(server)
	c.registerMCPWriteTools(server)
	c.registerMCPOperationTools(server)
	c.registerMCPProcessTools(server)
	c.registerMCPFileTools(server)
	c.registerMCPFileV2Tools(server)
	c.registerMCPSessionTools(server)
	c.registerMCPAutomationTools(server)
	c.registerMCPComputerTools(server)
	c.registerMCPMachineDomainTools(server)
	return server
}

func (c *client) registerMCPReadTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "get_control", Description: "Read the current control epoch and runtime capabilities."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpRequest(ctx, http.MethodGet, "control", nil, mcpWriteIntent{}, 0)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "list_machines", Description: "Read a page of workspaces visible to the current credential."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			Cursor string `json:"cursor,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			path := "machines"
			if input.Cursor != "" {
				path += "?cursor=" + url.QueryEscape(input.Cursor)
			}
			return c.mcpRequest(ctx, http.MethodGet, path, nil, mcpWriteIntent{}, 0)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_machine", Description: "Read machine state, capabilities and binding generation."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			MachineID string `json:"machine_id"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpRequest(ctx, http.MethodGet, res("machines", input.MachineID), nil, mcpWriteIntent{}, 0)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_snapshot_version", Description: "Read a fixed snapshot ID and its saved Automation policy and job count."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			SnapshotID string `json:"snapshot_id"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if input.SnapshotID == "" {
				return nil, nil, errors.New("provide the fixed snapshot ID")
			}
			return c.mcpGet(ctx, res("snapshots", input.SnapshotID))
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_operation", Description: "Read a durable operation including its ready or failed children."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			OperationID string `json:"operation_id"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpRequest(ctx, http.MethodGet, res("operations", input.OperationID), nil, mcpWriteIntent{}, 0)
		})
}

func (c *client) registerMCPWriteTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "create_machine", Description: "Submit a workspace create request and return its operation ID."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpWriteIntent
			Spec map[string]any `json:"spec" jsonschema:"CreateMachine request as defined in the platform API"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpRequest(ctx, http.MethodPost, "machines", input.Spec, input.mcpWriteIntent, 0)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "fork_batch", Description: "Submit a raw independent VM fork for an ordered child set and return the operation ID. Managed session branching is separate."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpMachineIntent
			Children []struct {
				Name string `json:"name"`
			} `json:"children"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpMachineRequest(ctx, input.mcpMachineIntent, "fork-batches", map[string]any{
				"children": input.Children, "require_independent": true,
			})
		})
	mcp.AddTool(server, &mcp.Tool{Name: "save_snapshot", Description: "Save a named VM snapshot and return its operation ID. Select managed_automations to restore eligible Automation jobs paused."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpMachineIntent
			Name               string `json:"name"`
			ManagedAutomations bool   `json:"managed_automations,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if input.Name == "" {
				return nil, nil, errors.New("provide the snapshot name")
			}
			body := map[string]any{"name": input.Name, "capture_mode": "vm"}
			if input.ManagedAutomations {
				body["managed_automations"] = true
			}
			return c.mcpMachineRequest(ctx, input.mcpMachineIntent, "snapshots", body)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "restore_snapshot_version", Description: "Restore a fixed snapshot ID or named version into a new machine. The saved Automation policy applies automatically."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpWriteIntent
			SnapshotID          string `json:"snapshot_id,omitempty"`
			SnapshotName        string `json:"snapshot_name,omitempty"`
			SnapshotVersion     string `json:"snapshot_version,omitempty"`
			Name                string `json:"name"`
			ManagedAutomations  *bool  `json:"managed_automations,omitempty"`
			VolumeRestorePolicy string `json:"volume_restore_policy,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if input.Name == "" {
				return nil, nil, errors.New("provide the new machine name")
			}
			body := mcpResult{"name": input.Name}
			switch {
			case input.SnapshotID != "" && input.SnapshotName == "" && input.SnapshotVersion == "":
				body["snapshot_id"] = input.SnapshotID
			case input.SnapshotID == "" && input.SnapshotName != "" && input.SnapshotVersion != "":
				body["snapshot_name"], body["snapshot_version"] = input.SnapshotName, input.SnapshotVersion
			default:
				return nil, nil, errors.New("provide one fixed snapshot ID or both snapshot_name and snapshot_version")
			}
			if input.ManagedAutomations != nil {
				body["managed_automations"] = *input.ManagedAutomations
			}
			if input.VolumeRestorePolicy != "" {
				body["volume_restore_policy"] = input.VolumeRestorePolicy
			}
			return c.mcpRequest(ctx, http.MethodPost, "restores", body, input.mcpWriteIntent, 0)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "change_power", Description: "Submit a start, stop, standby, wake or hibernate request and return the operation ID."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpMachineIntent
			Action string `json:"action"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			switch input.Action {
			case "start", "stop", "standby", "wake", "hibernate":
				return c.mcpMachineRequest(ctx, input.mcpMachineIntent, input.Action, map[string]any{})
			default:
				return nil, nil, errors.New("action must be start, stop, standby, wake or hibernate")
			}
		})
	mcp.AddTool(server, &mcp.Tool{Name: "start_task", Description: "Submit a persistent task inside an authorized workspace and return the operation ID."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpMachineIntent
			Spec map[string]any `json:"spec" jsonschema:"Persistent task request as defined in the platform API"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpMachineRequest(ctx, input.mcpMachineIntent, "tasks", input.Spec)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "exec_guest", Description: "Start a foreground execution inside an authorized workspace and return its session ID."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpWriteIntent
			MachineID string   `json:"machine_id"`
			Argv      []string `json:"argv"`
			Cwd       string   `json:"cwd,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if input.MachineID == "" || len(input.Argv) == 0 {
				return nil, nil, errors.New("provide a machine ID and guest command arguments")
			}
			return c.mcpRequest(ctx, http.MethodPost, res("machines", input.MachineID)+"/exec", map[string]any{
				"argv": input.Argv, "cwd": input.Cwd,
			}, input.mcpWriteIntent, 0)
		})
}

func (c *client) registerMCPOperationTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "wait_operation", Description: "Observe an operation until terminal. Set success to require a successful result. Timeout or interruption only ends observation."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpOperationID
			TimeoutMS int64 `json:"timeout_ms,omitempty" jsonschema:"Local wait deadline in milliseconds, 1 to 300000 (default 180000)"`
			Success   bool  `json:"success,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpWaitOperation(ctx, input.OperationID, input.TimeoutMS, input.Success)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "cancel_operation", Description: "Request cancellation of an operation and return the current receipt. Cancellation depends on the operation stage."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpOperationID
			mcpWriteIntent
			Revision int64 `json:"revision,omitempty" jsonschema:"Observed operation revision when applying a compare-and-set"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpRequest(ctx, http.MethodPost, res("operations", input.OperationID)+"/cancel", mcpResult{}, input.mcpWriteIntent, input.Revision)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "delete_machine", Description: "Submit deletion for the observed machine revision and binding generation. Return its operation ID for wait_operation."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input mcpMachineIntent) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpMachineWrite(ctx, http.MethodDelete, input, "", mcpResult{})
		})
}

func (c *client) registerMCPProcessTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "list_tasks", Description: "List a page of persistent tasks for a machine."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpMachineID
			mcpPage
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpList(ctx, res("machines", input.MachineID)+"/tasks", input.mcpPage)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_task", Description: "Read a task's state, receipt, exit code and signal when recorded."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input mcpTaskID) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpGet(ctx, res("tasks", input.TaskID))
		})
	mcp.AddTool(server, &mcp.Tool{Name: "read_task_output", Description: "Read a bounded byte page from stdout or stderr. Resume at next and check gap and complete."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpTaskID
			Stream string `json:"stream,omitempty" jsonschema:"stdout (default) or stderr"`
			Offset int64  `json:"offset,omitempty"`
			Limit  int    `json:"limit,omitempty" jsonschema:"Maximum output bytes, 1 to 65536 (default 65536)"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if input.Offset < 0 || input.Limit < 0 || input.Limit > 65536 {
				return nil, nil, errors.New("provide a nonnegative offset and a limit up to 65536 bytes")
			}
			if input.Stream != "" && input.Stream != "stdout" && input.Stream != "stderr" {
				return nil, nil, errors.New("stream must be stdout or stderr")
			}
			if input.Limit == 0 {
				input.Limit = 65536
			}
			q := url.Values{"stream": {input.Stream}, "offset": {strconv.FormatInt(input.Offset, 10)}, "limit": {strconv.Itoa(input.Limit)}}
			return c.mcpGet(ctx, res("tasks", input.TaskID)+"/output?"+q.Encode())
		})
	mcp.AddTool(server, &mcp.Tool{Name: "cancel_task", Description: "Submit a persistent task cancellation against the observed machine revision. Return an operation receipt."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpTaskID
			mcpWriteIntent
			Revision     int64 `json:"revision" jsonschema:"Current revision of the task's machine"`
			GraceSeconds *int  `json:"grace_seconds,omitempty" jsonschema:"Seconds before escalation, 0 to 300 (default 5)"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			grace := 5
			if input.GraceSeconds != nil {
				grace = *input.GraceSeconds
			}
			if input.Revision < 1 || grace < 0 || grace > 300 {
				return nil, nil, errors.New("provide the machine revision and a grace period from 0 to 300 seconds")
			}
			return c.mcpRequest(ctx, http.MethodPost, res("tasks", input.TaskID)+"/cancel",
				mcpResult{"grace_seconds": grace}, input.mcpWriteIntent, input.Revision)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "list_execs", Description: "List a page of foreground executions for a machine."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpMachineID
			mcpPage
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpList(ctx, res("machines", input.MachineID)+"/execs", input.mcpPage)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_exec", Description: "Read an execution session's status and exit code. Use read_exec_output to read retained bytes."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input mcpExecID) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpGet(ctx, res("execs", input.ExecID))
		})
	mcp.AddTool(server, &mcp.Tool{Name: "read_exec_output", Description: "Read a bounded page of stdout, stderr or PTY bytes. Resume at next, report gap, and drain to end after done."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpExecID
			Cursor int64 `json:"cursor,omitempty"`
			Limit  int   `json:"limit,omitempty" jsonschema:"Maximum output bytes, 1 to 524288 (default 65536)"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if input.Cursor < 0 || input.Limit < 0 || input.Limit > 512<<10 {
				return nil, nil, errors.New("provide a nonnegative cursor and a limit up to 524288 bytes")
			}
			if input.Limit == 0 {
				input.Limit = 65536
			}
			q := url.Values{"cursor": {strconv.FormatInt(input.Cursor, 10)}, "limit": {strconv.Itoa(input.Limit)}}
			return c.mcpGet(ctx, res("execs", input.ExecID)+"/output?"+q.Encode())
		})
	mcp.AddTool(server, &mcp.Tool{Name: "terminate_exec", Description: "Terminate the caller-owned execution session by ID. Use get_exec to observe the final state."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input mcpExecID) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpRequest(ctx, http.MethodDelete, res("execs", input.ExecID), nil, mcpWriteIntent{}, 0)
		})
}

func (c *client) registerMCPFileTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "list_files", Description: "List a page of entries in a live guest directory."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpMachineID
			mcpPage
			Path string `json:"path,omitempty" jsonschema:"Absolute guest directory path"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			q, err := input.mcpPage.query()
			if err != nil {
				return nil, nil, err
			}
			if input.Path != "" {
				q.Set("path", input.Path)
			}
			return c.mcpGet(ctx, res("machines", input.MachineID)+"/files/list?"+q.Encode())
		})
	mcp.AddTool(server, &mcp.Tool{Name: "read_file", Description: "Read up to 1 MiB from a live file at a byte offset of up to 16 MiB. Subsequent calls read the current file again."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpMachineID
			Path   string `json:"path" jsonschema:"Absolute guest file path"`
			Offset int64  `json:"offset,omitempty"`
			Length int    `json:"length,omitempty" jsonschema:"Bytes to return, 1 to 1048576 (default 65536)"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpReadFile(ctx, input.MachineID, input.Path, input.Offset, input.Length)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "write_file", Description: "Replace a guest file using up to 1 MiB of decoded data and the observed machine revision. Return the upload receipt."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			mcpMachineID
			mcpWriteIntent
			Path     string `json:"path" jsonschema:"Absolute guest file path"`
			Data     string `json:"data_base64"`
			Revision int64  `json:"revision" jsonschema:"Current machine revision"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if input.Revision < 1 || input.Path == "" {
				return nil, nil, errors.New("provide an absolute guest file path and machine revision")
			}
			if len(input.Data) > base64.StdEncoding.EncodedLen(mcpFileWindow) {
				return nil, nil, errors.New("file exceeds the 1 MiB MCP write limit")
			}
			data, err := base64.StdEncoding.Strict().DecodeString(input.Data)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid data_base64: %w", err)
			}
			if len(data) > mcpFileWindow {
				return nil, nil, errors.New("file exceeds the 1 MiB MCP write limit")
			}
			q := url.Values{"path": {input.Path}}
			return c.mcpRequestBody(ctx, http.MethodPut, res("machines", input.MachineID)+"/files?"+q.Encode(),
				bytes.NewReader(data), "application/octet-stream", input.mcpWriteIntent, input.Revision)
		})
}

func (c *client) mcpWaitOperation(ctx context.Context, id string, timeoutMS int64, success bool) (*mcp.CallToolResult, mcpResult, error) {
	if id == "" || timeoutMS < 0 || timeoutMS > 300000 {
		return nil, nil, errors.New("provide an operation ID and a timeout up to 300000 milliseconds")
	}
	if timeoutMS == 0 {
		timeoutMS = 180000
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	ticker := time.NewTicker(350 * time.Millisecond)
	defer ticker.Stop()
	var last mcpResult
	for {
		toolError, receipt, err := c.mcpGet(ctx, res("operations", id))
		if ctx.Err() != nil {
			break
		}
		if toolError != nil || err != nil {
			return toolError, receipt, err
		}
		state, _ := receipt["state"].(string)
		effect, _ := receipt["effect"].(string)
		if receipt["operation_id"] != id || state == "" {
			return nil, nil, errors.New("invalid operation observation")
		}
		last = receipt
		if (operation{State: state}).terminal() {
			if success && (state != "succeeded" || effect == "partial" || effect == "unknown") {
				detail := mcpResult{
					"code":    "OPERATION_" + strings.ToUpper(state),
					"message": "Operation did not complete successfully with a known effect",
				}
				if effect == "unknown" {
					detail["code"] = "OUTCOME_UNKNOWN"
				} else if effect == "partial" {
					detail["code"] = "OPERATION_PARTIAL"
				}
				if stored, ok := receipt["error"].(map[string]any); ok {
					for key, value := range stored {
						detail[key] = value
					}
				}
				detail["operation_id"], detail["effect"] = id, effect
				return mcpErrorResult(mcpResult{"operation": receipt, "error": detail})
			}
			return nil, receipt, nil
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
			continue
		}
		break
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, nil, ctx.Err()
	}
	effect, _ := last["effect"].(string)
	if effect == "" || effect == "none" {
		effect = "unknown"
	}
	return mcpErrorResult(mcpResult{"operation": last, "error": mcpResult{
		"code": "OPERATION_WAIT_TIMEOUT", "operation_id": id, "effect": effect,
		"message": "Wait deadline exceeded. Use wait_operation to resume observing.", "retry": "poll_operation",
	}})
}

func (c *client) mcpReadFile(ctx context.Context, id, path string, offset int64, length int) (*mcp.CallToolResult, mcpResult, error) {
	if path == "" || offset < 0 || offset > mcpMaxFileOffset || length < 0 || length > mcpFileWindow {
		return nil, nil, errors.New("provide an absolute guest path, an offset up to 16 MiB and a length up to 1 MiB")
	}
	if length == 0 {
		length = 65536
	}
	q := url.Values{"path": {path}}
	r, err := c.request(ctx, http.MethodGet, res("machines", id)+"/files?"+q.Encode(), nil, nil)
	if err != nil {
		return mcpRequestError(err, http.MethodGet, "", mcpWriteIntent{}, 0, "")
	}
	defer r.Body.Close()
	const source = "live-stream"
	if offset > 0 {
		if _, err := io.CopyN(io.Discard, r.Body, offset); err != nil {
			if !errors.Is(err, io.EOF) {
				return nil, nil, err
			}
			return nil, mcpResult{"offset": offset, "next_offset": offset, "complete": true, "data_base64": "", "source": source}, nil
		}
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, int64(length)+1))
	if err != nil {
		return nil, nil, err
	}
	complete := len(data) <= length
	data = data[:min(len(data), length)]
	return nil, mcpResult{
		"offset": offset, "next_offset": offset + int64(len(data)), "complete": complete,
		"data_base64": base64.StdEncoding.EncodeToString(data), "source": source,
	}, nil
}

func (c *client) mcpList(ctx context.Context, path string, page mcpPage) (*mcp.CallToolResult, mcpResult, error) {
	q, err := page.query()
	if err != nil {
		return nil, nil, err
	}
	return c.mcpGet(ctx, path+"?"+q.Encode())
}

func (c *client) mcpGet(ctx context.Context, path string) (*mcp.CallToolResult, mcpResult, error) {
	return c.mcpRequest(ctx, http.MethodGet, path, nil, mcpWriteIntent{}, 0)
}

func (c *client) mcpMachineRequest(ctx context.Context, input mcpMachineIntent, suffix string, body map[string]any) (*mcp.CallToolResult, mcpResult, error) {
	return c.mcpMachineWrite(ctx, http.MethodPost, input, suffix, body)
}

func (c *client) mcpMachineWrite(ctx context.Context, method string, input mcpMachineIntent, suffix string, body map[string]any) (*mcp.CallToolResult, mcpResult, error) {
	if input.MachineID == "" || input.Revision < 1 || input.Generation < 1 || body == nil {
		return nil, nil, errors.New("provide the machine ID, current revision and binding generation")
	}
	body["expected_generation"] = input.Generation
	path := res("machines", input.MachineID)
	if suffix != "" {
		path += "/" + suffix
	}
	return c.mcpRequest(ctx, method, path, body, input.mcpWriteIntent, input.Revision)
}

func (c *client) mcpRequest(ctx context.Context, method, path string, payload any, intent mcpWriteIntent, revision int64) (*mcp.CallToolResult, mcpResult, error) {
	if payload == nil {
		if method == http.MethodPost {
			return nil, nil, errors.New("provide a control epoch, stable idempotency key and request body")
		}
		return c.mcpRequestBody(ctx, method, path, nil, "", intent, revision)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	return c.mcpRequestBody(ctx, method, path, bytes.NewReader(data), "application/json", intent, revision)
}

func (c *client) mcpRequestBody(ctx context.Context, method, path string, body io.Reader, contentType string, intent mcpWriteIntent, revision int64) (*mcp.CallToolResult, mcpResult, error) {
	headers := make(http.Header)
	if body != nil {
		if intent.ControlEpoch == "" || intent.IdempotencyKey == "" {
			return nil, nil, errors.New("provide a control epoch, stable idempotency key and request body")
		}
		headers.Set("Content-Type", contentType)
		headers.Set("If-Control-Epoch", intent.ControlEpoch)
		headers.Set("Idempotency-Key", intent.IdempotencyKey)
		if revision > 0 {
			headers.Set("If-Match", fmt.Sprintf(`"%d"`, revision))
		}
	}
	return c.mcpHTTPResult(ctx, method, path, body, headers, intent, revision)
}

func (c *client) mcpReadJSONPost(ctx context.Context, path string, payload mcpResult) (*mcp.CallToolResult, mcpResult, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	return c.mcpHTTPResult(ctx, http.MethodPost, path, bytes.NewReader(data),
		http.Header{"Content-Type": {"application/json"}}, mcpWriteIntent{}, 0)
}

func (c *client) mcpHTTPResult(ctx context.Context, method, path string, body io.Reader, headers http.Header, intent mcpWriteIntent, revision int64) (*mcp.CallToolResult, mcpResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	r, err := c.request(ctx, method, path, body, headers)
	if err != nil {
		return mcpRequestError(err, method, path, intent, revision, "")
	}
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, mcpMaxResult+1))
	if err != nil {
		return mcpRequestError(err, method, path, intent, revision, r.Header.Get("Location"))
	}
	if len(data) > mcpMaxResult {
		return mcpRequestError(errors.New("platform response exceeds the MCP result limit"), method, path, intent, revision, r.Header.Get("Location"))
	}
	var result mcpResult
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil {
		return mcpRequestError(err, method, path, intent, revision, r.Header.Get("Location"))
	}
	return nil, result, nil
}

func mcpRequestError(err error, method, path string, intent mcpWriteIntent, revision int64, location string) (*mcp.CallToolResult, mcpResult, error) {
	var failure *apiError
	var result mcpResult
	if errors.As(err, &failure) {
		result = mcpResult{"status": failure.Status, "error": failure.Detail}
		if failure.Detail.Effect != "unknown" && failure.Detail.Code != "OUTCOME_UNKNOWN" &&
			(failure.Detail.Code != "" || failure.Status < 500) {
			return mcpErrorResult(result)
		}
	}
	if intent.IdempotencyKey != "" {
		if result == nil {
			result = mcpResult{"error": mcpResult{
				"code": "OUTCOME_UNKNOWN", "effect": "unknown", "retry": "verify_original_intent",
				"message": "The platform write outcome is unknown. Recover the original intent before resubmitting.",
			}}
		}
		result["intent"] = intent
		result["method"] = method
		result["path"] = path
		if revision > 0 {
			result["revision"] = revision
		}
		if id, ok := strings.CutPrefix(location, "/v1/operations/"); ok && validResourceID(id) {
			result["operation_id"] = id
		}
		if id, ok := strings.CutPrefix(location, "/v1/execs/"); ok && validResourceID(id) {
			result["exec_id"] = id
		}
		if id, ok := strings.CutPrefix(location, "/v1/automation-runs/"); ok && validResourceID(id) {
			result["run_id"] = id
		}
		return mcpErrorResult(result)
	}
	if result != nil {
		return mcpErrorResult(result)
	}
	return nil, nil, err
}

func mcpErrorResult(detail mcpResult) (*mcp.CallToolResult, mcpResult, error) {
	encoded, err := json.Marshal(detail)
	if err != nil {
		return nil, nil, err
	}
	if len(encoded) > mcpMaxResult {
		return nil, nil, errors.New("platform response exceeds the MCP result limit")
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}}}, detail, nil
}
