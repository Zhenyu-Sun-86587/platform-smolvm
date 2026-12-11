package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"sandbox-platform/internal/apitypes"
	"sandbox-platform/internal/brand"

	"github.com/spf13/cobra"
)

const automationRunsPath = "automation-runs"
const automationJobsPath = "automations"

type automationCLIRunRequest struct {
	EntryPath          string   `json:"entry_path"`
	Args               []string `json:"args,omitempty"`
	RequestID          string   `json:"request_id"`
	ExpectedGeneration int64    `json:"expected_generation,omitempty"`
}

type automationCLIRecord struct {
	ID         string `json:"id"`
	JobID      string `json:"job_id"`
	EntryPath  string `json:"entry_path"`
	MachineID  string `json:"machine_id"`
	TaskID     string `json:"task_id"`
	State      string `json:"state"`
	Generation int64  `json:"generation"`
	Attempt    int    `json:"attempt"`
	ExitCode   *int   `json:"exit_code"`
	Error      string `json:"error"`
	Bindings   []struct {
		Toolkit          string `json:"toolkit"`
		Alias            string `json:"alias"`
		AuthorizationURL string `json:"authorization_url"`
	} `json:"bindings"`
}

func (c *client) automationCommand() *cobra.Command {
	var which, receiptMachine string
	group := sub("run ENTRY.run.ts [-- ARGS...]", "Run and observe TypeScript automations", cobra.MinimumNArgs(1), func(cmd *cobra.Command, args []string) error {
		if which == "" {
			return errors.New("provide --machine with the Guest containing the script")
		}
		if name := args[0]; !path.IsAbs(name) || path.Clean(name) != name || !strings.HasSuffix(name, ".run.ts") {
			return errors.New("provide an absolute, normalized Guest .run.ts entry path")
		}
		return c.runAutomation(cmd, which, args[0], args[1:])
	})
	group.Aliases = []string{"automation"}
	group.Flags().StringVarP(&which, "machine", "m", "", "Machine containing the Guest script")
	connect := c.composioConnect()
	connect.Use = "auth TOOLKIT"
	connect.Short = "Authorize a toolkit account and wait for it to become active"
	wait := connect.Flags().Lookup("wait")
	wait.DefValue = "3m"
	_ = wait.Value.Set(wait.DefValue)

	receipt := sub("receipt RUN_OR_REQUEST", "Show a run by ID or original request ID", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if receiptMachine == "" {
			return c.show(cmd, res(automationRunsPath, args[0]))
		}
		id, err := c.machineID(cmd.Context(), receiptMachine)
		if err != nil {
			return err
		}
		return c.show(cmd, res("machines", id)+"/automation-runs/by-request/"+url.PathEscape(args[0]))
	})
	receipt.Flags().StringVarP(&receiptMachine, "machine", "m", "", "Machine for an original request lookup")
	group.AddCommand(receipt, c.automationInit(), connect, c.automationCatalogue("list"), c.automationCatalogue("search"),
		c.automationCatalogue("toolkit"), c.automationTool(false), c.automationJobs(), c.automationLogs(),
		sub("status JOB", "Show the persisted Automation Job", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, res(automationJobsPath, args[0]))
		}))
	for _, action := range []struct{ name, help, method, suffix string }{
		{"stop", "Stop a Job and keep its record", http.MethodPost, "/stop"},
		{"restart", "Restart a Job using the current Guest file", http.MethodPost, "/restart"},
		{"remove", "Remove a Job and its registrations", http.MethodDelete, ""},
	} {
		cmd := sub(action.name+" JOB", action.help, cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			jobPath := res(automationJobsPath, args[0])
			var revision int64
			if action.name == "restart" {
				var job automationCLIRecord
				if err := c.get(cmd.Context(), jobPath, &job); err != nil {
					return err
				}
				machine, err := c.machine(cmd.Context(), job.MachineID)
				if err != nil {
					return err
				}
				revision = machine.Revision
			}
			raw, _, err := c.automationMutation(cmd, action.method, jobPath+action.suffix, struct{}{}, revision)
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				return nil
			}
			return c.print(cmd, raw)
		})
		if action.name == "remove" {
			cmd.Aliases = []string{"rm"}
		}
		group.AddCommand(cmd)
	}
	return group
}

func (c *client) automationMutation(cmd *cobra.Command, method, target string, payload any, revision int64) (json.RawMessage, http.Header, error) {
	headers, err := c.intent(cmd.Context(), revision)
	if err != nil {
		return nil, nil, err
	}
	if run, ok := payload.(*automationCLIRunRequest); ok {
		run.RequestID = headers.Get("Idempotency-Key")
	}
	headers.Set("Content-Type", "application/json")
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, headers, err
	}
	resp, err := c.request(cmd.Context(), method, target, bytes.NewReader(body), headers)
	if err != nil {
		return nil, headers, c.mutationError(cmd, method, target, headers, 0, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, headers, nil
	}
	var raw json.RawMessage
	err = json.NewDecoder(resp.Body).Decode(&raw)
	return raw, headers, err
}

func (c *client) runAutomation(cmd *cobra.Command, which, entry string, args []string) error {
	machine, err := c.machine(cmd.Context(), which)
	if err != nil {
		return err
	}
	return c.runMachineAutomation(cmd, machine.ID, machine.Generation, machine.Revision, entry, args, false)
}

func (c *client) runMachineAutomation(cmd *cobra.Command, machineID string, generation, revision int64, entry string, args []string, guest bool) error {
	timeout := c.waitTimeout
	if timeout <= 0 && !c.noWait {
		return errors.New("--wait-timeout must be positive")
	}
	target := res("machines", machineID) + "/automations/run"
	input := &automationCLIRunRequest{EntryPath: entry, Args: args, ExpectedGeneration: generation}
	command := brand.Command + " run"
	if guest {
		command = brand.Command + " guest run"
	}
	raw, headers, err := c.automationMutation(cmd, http.MethodPost, target, input, revision)
	if err != nil {
		var response *apiError
		if !c.jsonOutput && headers != nil && (!errors.As(err, &response) || response.Status >= 500 || response.Detail.Effect == "unknown") {
			if guest {
				fmt.Fprintf(cmd.ErrOrStderr(), "Recover the run with %s receipt %s --request\n", command, input.RequestID)
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "Recover the run with %s receipt %s --machine %s\n", command, input.RequestID, machineID)
			}
		}
		return err
	}
	var run automationCLIRecord
	if err = json.Unmarshal(raw, &run); err != nil {
		return err
	}
	if run.ID == "" {
		return errors.New("Automation start returned an empty run ID")
	}
	if c.noWait {
		return c.print(cmd, raw)
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
	defer cancel()
	logs := newAutomationLogCursor(0)
	for {
		switch {
		case run.State == "background", run.State == "blocked":
			if run.State == "blocked" && run.JobID != "" {
				var blocked automationCLIRecord
				if err := c.get(ctx, res(automationJobsPath, run.JobID), &blocked); err == nil {
					run.Bindings = blocked.Bindings
				}
			}
			if c.jsonOutput {
				return c.print(cmd, raw)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", run.JobID, run.State)
			if run.Error != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), run.Error)
			}
			for _, binding := range run.Bindings {
				alias := binding.Alias
				if alias == "" {
					alias = "default account"
				}
				if binding.AuthorizationURL != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Authorize %s (%s) at %s\n", binding.Toolkit, alias, binding.AuthorizationURL)
				} else if run.State == "blocked" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Connection required for %s (%s)\n", binding.Toolkit, alias)
				}
			}
			fmt.Fprintln(cmd.ErrOrStderr(), command+" logs "+run.JobID+" --follow")
			return nil
		}
		if run.TaskID != "" || run.State == "exited" {
			logs.selectRun(run)
			if err := c.automationOutput(ctx, cmd, res(automationRunsPath, run.ID)+"/logs", logs); err != nil {
				return err
			}
		}
		if run.State == "failed" || run.State == "exited" {
			if c.jsonOutput {
				if err := c.print(cmd, raw); err != nil {
					return err
				}
			}
			if run.ExitCode != nil && *run.ExitCode != 0 {
				return exitStatus(*run.ExitCode)
			}
			if run.State == "failed" {
				if run.Error == "" {
					run.Error = "Automation failed"
				}
				return errors.New(run.Error)
			}
			return nil
		}
		if err := waitAutomation(ctx, 400*time.Millisecond); err != nil {
			return fmt.Errorf("observe run %s using %s receipt %s: %w", run.ID, command, run.ID, err)
		}
		if err := c.get(ctx, res(automationRunsPath, run.ID), &raw); err != nil {
			return err
		}
		run = automationCLIRecord{}
		if err := json.Unmarshal(raw, &run); err != nil {
			return err
		}
	}
}

func (c *client) automationJobs() *cobra.Command {
	var machine string
	cmd := sub("jobs", "List persisted Automation Jobs", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		query := url.Values{"limit": {"100"}}
		if machine != "" {
			id, err := c.machineID(cmd.Context(), machine)
			if err != nil {
				return err
			}
			query.Set("machine_id", id)
		}
		items := []json.RawMessage{}
		for {
			var page struct {
				Items []json.RawMessage `json:"items"`
				Next  string            `json:"next_cursor"`
			}
			if err := c.get(cmd.Context(), automationJobsPath+"?"+query.Encode(), &page); err != nil {
				return err
			}
			items = append(items, page.Items...)
			if page.Next == "" {
				break
			}
			if page.Next == query.Get("cursor") {
				return errors.New("the Automation Job listing cursor did not advance")
			}
			query.Set("cursor", page.Next)
		}
		if c.jsonOutput {
			return c.print(cmd, map[string]any{"items": items})
		}
		for _, raw := range items {
			var job automationCLIRecord
			if err := json.Unmarshal(raw, &job); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\t%d\n", job.ID, job.State, job.MachineID, job.EntryPath, job.Generation)
		}
		return nil
	})
	cmd.Flags().StringVarP(&machine, "machine", "m", "", "Filter by machine")
	return cmd
}

func waitAutomation(ctx context.Context, duration time.Duration) error {
	delay := time.NewTimer(duration)
	defer delay.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-delay.C:
		return nil
	}
}

type automationLogCursor struct {
	offset     map[string]int64
	generation int64
	task       string
	selected   bool
}

func newAutomationLogCursor(offset int64) *automationLogCursor {
	return &automationLogCursor{offset: map[string]int64{"stdout": offset, "stderr": offset}}
}

func (logs *automationLogCursor) selectRun(record automationCLIRecord) {
	if logs.selected && (logs.generation != record.Generation || logs.task != record.TaskID) {
		logs.offset["stdout"], logs.offset["stderr"] = 0, 0
	}
	logs.generation, logs.task, logs.selected = record.Generation, record.TaskID, true
}

func (c *client) automationLogs() *cobra.Command {
	var follow bool
	var offset int64
	cmd := sub("logs JOB", "Read logs for the current Automation generation", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if offset < 0 {
			return errors.New("--offset cannot be negative")
		}
		ctx := cmd.Context()
		logs := newAutomationLogCursor(offset)
		job := res(automationJobsPath, args[0])
		for {
			var record automationCLIRecord
			if err := c.get(ctx, job, &record); err != nil {
				return err
			}
			logs.selectRun(record)
			if record.TaskID != "" {
				if err := c.automationOutput(ctx, cmd, job+"/logs", logs); err != nil {
					var api *apiError
					if !follow || !errors.As(err, &api) || api.Status != http.StatusConflict {
						return err
					}
				}
			}
			if !follow {
				return nil
			}
			if err := waitAutomation(ctx, time.Second); err != nil {
				if errors.Is(err, context.Canceled) {
					return nil
				}
				return err
			}
		}
	})
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Follow logs across Job restarts")
	cmd.Flags().Int64Var(&offset, "offset", 0, "First byte to read from each stream")
	return cmd
}

func (c *client) automationOutput(ctx context.Context, cmd *cobra.Command, endpoint string, logs *automationLogCursor) error {
	for _, stream := range []string{"stdout", "stderr"} {
		for {
			offset := logs.offset[stream]
			params := url.Values{"stream": {stream}, "offset": {strconv.FormatInt(offset, 10)}}
			if logs.generation > 0 {
				params.Set("generation", strconv.FormatInt(logs.generation, 10))
			}
			if logs.task != "" {
				params.Set("task_id", logs.task)
			}
			var output struct {
				apitypes.TaskOutput
				DataBase64 []byte `json:"data_base64"`
			}
			if err := c.get(ctx, endpoint+"?"+params.Encode(), &output); err != nil {
				return err
			}
			if output.Data == nil {
				output.Data = output.DataBase64
			}
			if c.jsonOutput {
				if len(output.Data) > 0 || output.Gap {
					output.Stream = stream
					record := struct {
						Type       string `json:"type"`
						Generation int64  `json:"generation,omitempty"`
						TaskID     string `json:"task_id,omitempty"`
						apitypes.TaskOutput
					}{"log", logs.generation, logs.task, output.TaskOutput}
					if err := c.print(cmd, record); err != nil {
						return err
					}
				}
			} else {
				if output.Gap {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s log bytes before %d are no longer retained\n", stream, output.Start)
				}
				dest := cmd.OutOrStdout()
				if stream == "stderr" {
					dest = cmd.ErrOrStderr()
				}
				if _, err := dest.Write(output.Data); err != nil {
					return err
				}
			}
			if output.Next <= offset {
				break
			}
			logs.offset[stream] = output.Next
			if output.CommittedTo > 0 && output.Next >= output.CommittedTo {
				break
			}
		}
	}
	return nil
}
