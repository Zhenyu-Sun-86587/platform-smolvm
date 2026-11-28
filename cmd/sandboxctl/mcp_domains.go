package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpSessionID struct {
	SessionID string `json:"session_id"`
}

type mcpJobID struct {
	JobID string `json:"job_id"`
}

type mcpRunID struct {
	RunID string `json:"run_id"`
}

func (c *client) registerMCPSessionTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "list_agent_sessions", Description: "List a page of Agent Sessions on a machine."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			mcpPage
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpList(ctx, res("machines", in.MachineID)+"/agents", in.mcpPage)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "start_agent_session", Description: "Start a new Session or a managed child Session using the original fork_operation_id and source_session_id."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineIntent
			Spec mcpResult `json:"spec" jsonschema:"Agent Session start request as defined by the platform API"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpMachineRequest(ctx, in.mcpMachineIntent, "agents", in.Spec)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_agent_session", Description: "Read a Session, its original message receipt, or one turn result."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpSessionID
			RequestID string `json:"request_id,omitempty"`
			TurnID    string `json:"turn_id,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			path := res("agents", in.SessionID)
			if in.RequestID != "" && in.TurnID != "" {
				return nil, nil, errors.New("provide at most one of request_id or turn_id")
			}
			if in.RequestID != "" {
				path += "/" + res("requests", in.RequestID)
			}
			if in.TurnID != "" {
				path += "/" + res("turns", in.TurnID)
			}
			return c.mcpGet(ctx, path)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "send_agent_message", Description: "Send one message and retain its request receipt. Use the same idempotency key to recover the original request."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpSessionID
			mcpWriteIntent
			Message mcpResult `json:"message" jsonschema:"Agent message input, scheduling mode and optional budgets"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpRequest(ctx, http.MethodPost, res("agents", in.SessionID)+"/messages", in.Message, in.mcpWriteIntent, 0)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "read_agent_events", Description: "Read a bounded Session event page. Resume at next_after_seq and handle a reported history gap."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpSessionID
			AfterSeq int64 `json:"after_seq,omitempty"`
			Limit    int   `json:"limit,omitempty" jsonschema:"Event page from 1 to 100 (default 20)"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.AfterSeq < 0 || in.AfterSeq > 1<<53-1 || in.Limit < 0 || in.Limit > 100 {
				return nil, nil, errors.New("provide a nonnegative event sequence and a limit up to 100")
			}
			if in.Limit == 0 {
				in.Limit = 20
			}
			q := url.Values{"after_seq": {strconv.FormatInt(in.AfterSeq, 10)}, "limit": {strconv.Itoa(in.Limit)}}
			return c.mcpGet(ctx, res("agents", in.SessionID)+"/events?"+q.Encode())
		})
	mcp.AddTool(server, &mcp.Tool{Name: "change_agent_session", Description: "Interrupt a turn or queued message, or close a Session. The Session receipt remains readable."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpSessionID
			mcpWriteIntent
			Action    string `json:"action" jsonschema:"interrupt or close"`
			TurnID    string `json:"turn_id,omitempty"`
			MessageID string `json:"message_id,omitempty"`
			WhenDone  bool   `json:"when_done,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			var body mcpResult
			switch in.Action {
			case "interrupt":
				if (in.TurnID == "") == (in.MessageID == "") || in.WhenDone {
					return nil, nil, errors.New("interrupt requires one turn_id or message_id")
				}
				if in.TurnID != "" {
					body = mcpResult{"turn_id": in.TurnID}
				} else {
					body = mcpResult{"message_id": in.MessageID}
				}
			case "close":
				if in.TurnID != "" || in.MessageID != "" {
					return nil, nil, errors.New("close uses the Session ID")
				}
				body = mcpResult{"when_done": in.WhenDone}
			default:
				return nil, nil, errors.New("choose interrupt or close")
			}
			return c.mcpRequest(ctx, http.MethodPost, res("agents", in.SessionID)+"/"+in.Action, body, in.mcpWriteIntent, 0)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "fork_managed_sessions", Description: "Capture an independent VM fork with recorded managed Session boundaries. Start each child Session explicitly after the fork completes."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineIntent
			Children []struct {
				Name string `json:"name"`
			} `json:"children"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpMachineRequest(ctx, in.mcpMachineIntent, "fork-batches",
				mcpResult{"children": in.Children, "managed_agent_sessions": true, "require_independent": true})
		})
}

func (c *client) registerMCPAutomationTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "start_automation", Description: "Run a Guest .run.ts entry and return the run and operation IDs."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineIntent
			EntryPath string   `json:"entry_path"`
			Args      []string `json:"args,omitempty"`
			RequestID string   `json:"request_id,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpMachineRequest(ctx, in.mcpMachineIntent, "automations/run",
				mcpResult{"entry_path": in.EntryPath, "args": in.Args, "request_id": in.RequestID})
		})
	mcp.AddTool(server, &mcp.Tool{Name: "list_automations", Description: "Read a page of Automation jobs, optionally scoped to one machine."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpPage
			MachineID string `json:"machine_id,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			q, err := in.mcpPage.query()
			if err != nil {
				return nil, nil, err
			}
			if in.MachineID != "" {
				q.Set("machine_id", in.MachineID)
			}
			return c.mcpGet(ctx, "automations?"+q.Encode())
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_automation_run", Description: "Read an Automation run by ID, or recover the original request by machine_id and request_id."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			RunID     string `json:"run_id,omitempty"`
			MachineID string `json:"machine_id,omitempty"`
			RequestID string `json:"request_id,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.RunID != "" && in.MachineID == "" && in.RequestID == "" {
				return c.mcpGet(ctx, res("automation-runs", in.RunID))
			}
			if in.RunID == "" && in.MachineID != "" && in.RequestID != "" {
				return c.mcpGet(ctx, res("machines", in.MachineID)+"/automation-runs/"+res("by-request", in.RequestID))
			}
			return nil, nil, errors.New("provide run_id or both machine_id and request_id")
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_automation_job", Description: "Read a persisted Automation job or its latest deliveries."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpJobID
			Deliveries bool `json:"deliveries,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			path := res("automations", in.JobID)
			if in.Deliveries {
				path += "/deliveries"
			}
			return c.mcpGet(ctx, path)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "read_automation_output", Description: "Read up to 64 KiB of an Automation run's output. Use generation and task_id to pin a cursor to its original source."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpRunID
			Stream     string `json:"stream,omitempty" jsonschema:"stdout (default) or stderr"`
			Offset     int64  `json:"offset,omitempty"`
			Limit      int    `json:"limit,omitempty" jsonschema:"Maximum output bytes, 1 to 65536 (default 65536)"`
			Generation int64  `json:"generation,omitempty"`
			TaskID     string `json:"task_id,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.Offset < 0 || in.Limit < 0 || in.Limit > 65536 || in.Generation < 0 {
				return nil, nil, errors.New("provide a nonnegative offset and generation and a limit up to 65536 bytes")
			}
			if in.Stream != "" && in.Stream != "stdout" && in.Stream != "stderr" {
				return nil, nil, errors.New("stream must be stdout or stderr")
			}
			if in.Limit == 0 {
				in.Limit = 65536
			}
			q := url.Values{"stream": {in.Stream}, "offset": {strconv.FormatInt(in.Offset, 10)}, "limit": {strconv.Itoa(in.Limit)}}
			if in.Generation > 0 {
				q.Set("generation", strconv.FormatInt(in.Generation, 10))
			}
			if in.TaskID != "" {
				q.Set("task_id", in.TaskID)
			}
			return c.mcpGet(ctx, res("automation-runs", in.RunID)+"/logs?"+q.Encode())
		})
	mcp.AddTool(server, &mcp.Tool{Name: "change_automation_job", Description: "Restart, stop, or remove a persisted Automation job. Restart requires the current machine revision."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpJobID
			mcpWriteIntent
			Action   string `json:"action" jsonschema:"restart, stop, or remove"`
			Revision int64  `json:"revision,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			path := res("automations", in.JobID)
			switch in.Action {
			case "restart":
				if in.Revision < 1 {
					return nil, nil, errors.New("provide the current machine revision for restart")
				}
				return c.mcpRequest(ctx, http.MethodPost, path+"/restart", mcpResult{}, in.mcpWriteIntent, in.Revision)
			case "stop":
				return c.mcpRequest(ctx, http.MethodPost, path+"/stop", mcpResult{}, in.mcpWriteIntent, 0)
			case "remove":
				return c.mcpRequest(ctx, http.MethodDelete, path, mcpResult{}, in.mcpWriteIntent, 0)
			default:
				return nil, nil, errors.New("choose restart, stop, or remove")
			}
		})
}

func (c *client) registerMCPComputerTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "inspect_computer", Description: "Read display fences, launchable apps, the drop target, or a previously submitted action receipt."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			Resource string `json:"resource" jsonschema:"display, apps, drop-target, or receipt"`
			ActionID string `json:"action_id,omitempty"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			path := res("machines", in.MachineID) + "/computer/"
			switch in.Resource {
			case "display", "apps", "drop-target":
				path += in.Resource
			case "receipt":
				if in.ActionID == "" {
					return nil, nil, errors.New("provide the original action ID")
				}
				path += res("actions", in.ActionID)
			default:
				return nil, nil, errors.New("choose display, apps, drop-target or receipt")
			}
			return c.mcpGet(ctx, path)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "computer_screenshot", Description: "Capture one screenshot. Use crop, scale or a compressed format to stay within the 4 MiB response limit."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			Options mcpResult `json:"options,omitempty" jsonschema:"Screenshot format, crop and scale from the platform API"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			body := in.Options
			if body == nil {
				body = mcpResult{}
			}
			return c.mcpReadJSONPost(ctx, res("machines", in.MachineID)+"/computer/screenshot", body)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "apply_computer_action", Description: "Submit one input using observed binding, execution and display generations. Observe the original action_id when its outcome is unknown."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			mcpWriteIntent
			BindingGeneration int64     `json:"binding_generation"`
			ExecutionEpoch    int64     `json:"execution_epoch"`
			DisplayGeneration int64     `json:"display_generation"`
			ActionID          string    `json:"action_id"`
			Action            mcpResult `json:"action"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.BindingGeneration < 1 || in.ExecutionEpoch < 1 || in.DisplayGeneration < 1 || in.ActionID == "" || in.Action == nil {
				return nil, nil, errors.New("provide the observed generations, original action ID and input")
			}
			body := mcpResult{"binding_generation": in.BindingGeneration, "execution_epoch": in.ExecutionEpoch,
				"display_generation": in.DisplayGeneration, "action_id": in.ActionID, "action": in.Action}
			return c.mcpRequest(ctx, http.MethodPost, res("machines", in.MachineID)+"/computer/actions", body, in.mcpWriteIntent, 0)
		})
}

func (c *client) registerMCPMachineDomainTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "inspect_machine_configuration", Description: "Read machine Spec, labels, ingress, private-network policy, effective storage or usage."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			Resource string `json:"resource" jsonschema:"spec, labels, ingress, network, networks, storage or metrics"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			switch in.Resource {
			case "spec", "labels", "ingress", "network", "networks", "storage", "metrics":
				return c.mcpGet(ctx, res("machines", in.MachineID)+"/"+in.Resource)
			default:
				return nil, nil, errors.New("choose spec, labels, ingress, network, networks, storage or metrics")
			}
		})
	mcp.AddTool(server, &mcp.Tool{Name: "change_machine_spec", Description: "Plan or apply a machine Spec patch. Apply requires the planned revision or hash and returns any Operation."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			ControlEpoch     string    `json:"control_epoch,omitempty" jsonschema:"Current control epoch when applying a patch"`
			IdempotencyKey   string    `json:"idempotency_key,omitempty" jsonschema:"Stable key when applying a patch"`
			Action           string    `json:"action" jsonschema:"plan or apply"`
			ExpectedRevision *int64    `json:"expected_revision,omitempty"`
			ExpectedHash     string    `json:"expected_hash,omitempty"`
			Patch            mcpResult `json:"patch"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.Patch == nil {
				return nil, nil, errors.New("provide a Spec patch")
			}
			body := mcpResult{"patch": in.Patch}
			if in.ExpectedRevision != nil {
				body["expected_revision"] = *in.ExpectedRevision
			}
			if in.ExpectedHash != "" {
				body["expected_hash"] = in.ExpectedHash
			}
			path := res("machines", in.MachineID) + "/spec"
			switch in.Action {
			case "plan":
				return c.mcpReadJSONPost(ctx, path+"/plan", body)
			case "apply":
				if in.ExpectedRevision == nil && in.ExpectedHash == "" {
					return nil, nil, errors.New("provide the observed Spec revision or hash")
				}
				intent := mcpWriteIntent{ControlEpoch: in.ControlEpoch, IdempotencyKey: in.IdempotencyKey}
				return c.mcpRequest(ctx, http.MethodPatch, path, body, intent, 0)
			default:
				return nil, nil, errors.New("choose plan or apply")
			}
		})
	mcp.AddTool(server, &mcp.Tool{Name: "list_machine_backups", Description: "Read a page of machine backups and their storage and capture status."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			mcpPage
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpList(ctx, res("machines", in.MachineID)+"/backups", in.mcpPage)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "migrate_machine", Description: "Submit a cold or supported live migration to a Worker and return its durable operation ID."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			mcpWriteIntent
			Revision       int64  `json:"revision"`
			TargetWorkerID string `json:"target_worker_id"`
			Mode           string `json:"mode,omitempty" jsonschema:"cold (default) or live"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			if in.Revision < 1 || in.TargetWorkerID == "" {
				return nil, nil, errors.New("provide a target Worker and the current machine revision")
			}
			if in.Mode == "" {
				in.Mode = "cold"
			}
			if in.Mode != "cold" && in.Mode != "live" {
				return nil, nil, errors.New("choose cold or live migration")
			}
			return c.mcpRequest(ctx, http.MethodPost, res("machines", in.MachineID)+"/migrations",
				mcpResult{"target_worker_id": in.TargetWorkerID, "mode": in.Mode}, in.mcpWriteIntent, in.Revision)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_machine_migration", Description: "Read the persisted migration phase, owner decision and connection outcome."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			mcpMachineID
			MigrationID string `json:"migration_id"`
		}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpGet(ctx, res("machines", in.MachineID)+"/"+res("migrations", in.MigrationID))
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_account_configuration", Description: "Read the active account defaults and current Worker placement and route-domain capability."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpGet(ctx, "account/config")
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_system_usage", Description: "Read platform metrics with their observation scope and availability."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpResult, error) {
			return c.mcpGet(ctx, "system/metrics")
		})
}
