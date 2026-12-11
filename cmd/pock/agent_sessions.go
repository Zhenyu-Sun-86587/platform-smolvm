package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/apitypes"
)

type agentCLIStart struct {
	Harness            string `json:"harness,omitempty"`
	Model              string `json:"model,omitempty"`
	Effort             string `json:"effort,omitempty"`
	Cwd                string `json:"cwd,omitempty"`
	AccountID          string `json:"account_id,omitempty"`
	GuestAccount       bool   `json:"guest_account,omitempty"`
	MaxSteps           int    `json:"max_steps,omitempty"`
	IdleReclaim        bool   `json:"idle_reclaim,omitempty"`
	RequestID          string `json:"request_id,omitempty"`
	ExpectedGeneration int64  `json:"expected_generation"`
	ForkOperationID    string `json:"fork_operation_id,omitempty"`
	SourceSessionID    string `json:"source_session_id,omitempty"`
}

type agentCLIMessage struct {
	RequestID   string `json:"request_id,omitempty"`
	Input       string `json:"input"`
	When        string `json:"when,omitempty"`
	TimeoutSecs int    `json:"timeout_secs,omitempty"`
	MaxSteps    int    `json:"max_steps,omitempty"`
}

type agentCLITurn struct {
	ID           string          `json:"turn_id"`
	FinishReason string          `json:"finish_reason,omitempty"`
	LastReply    string          `json:"last_reply,omitempty"`
	Usage        json.RawMessage `json:"usage,omitempty"`
	Error        string          `json:"error,omitempty"`
}

func agentCLIStartFlags(cmd *cobra.Command, start *agentCLIStart) {
	cmd.Flags().StringVar(&start.Harness, "harness", "", "Installed model harness")
	cmd.Flags().StringVar(&start.Model, "model", "", "Model exposed by the installed harness")
	cmd.Flags().StringVar(&start.Effort, "effort", "", "Reasoning effort exposed by the model")
	cmd.Flags().StringVar(&start.Cwd, "cwd", "", "Absolute working directory in the Guest")
	cmd.Flags().StringVar(&start.AccountID, "account", "", "Managed model account ID")
	cmd.Flags().BoolVar(&start.GuestAccount, "guest-account", false, "Select the Guest's own login")
	cmd.Flags().StringVar(&start.ForkOperationID, "fork-operation", "", "Managed Fork Operation receipt")
	cmd.Flags().StringVar(&start.SourceSessionID, "source-session", "", "Source session in the managed Fork receipt")
}

func agentCLIMessageFlags(cmd *cobra.Command, input *agentCLIMessage, fromStdin *bool) {
	cmd.Flags().StringVar(&input.When, "when", "next", "Deliver at the next turn or now")
	cmd.Flags().IntVar(&input.TimeoutSecs, "timeout-secs", 0, "Harness turn time limit")
	cmd.Flags().IntVar(&input.MaxSteps, "max-steps", 0, "Step limit for this turn")
	cmd.Flags().BoolVar(fromStdin, "stdin", false, "Read the message from standard input")
	cmd.Flags().StringVar(&input.RequestID, "request-id", "", "Stable message request ID")
}

func (c *client) agentSessions() *cobra.Command {
	group := &cobra.Command{Use: "agent", Aliases: []string{"agents"}, Short: "Run coding agents in a machine"}
	group.AddCommand(c.list("list MACHINE", "agents", true), c.showItem("agents"), c.agentLogin())
	group.AddCommand(sub("harnesses MACHINE", "Discover Guest harness versions and capabilities", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		path, err := c.machinePath(cmd.Context(), args[0], "/agent-harnesses")
		if err != nil {
			return err
		}
		return c.show(cmd, path)
	}))
	var startFlags agentCLIStart
	printStart := func(cmd *cobra.Command, machineRef string, flags agentCLIStart) error {
		session, op, err := c.agentStartForCLI(cmd, machineRef, flags, !c.noWait)
		if err != nil {
			return err
		}
		if c.noWait {
			return c.printOperationReceipt(cmd, op, &operationSummary{action: "Start Agent session"})
		}
		if !c.jsonOutput {
			session.OperationID, session.ForkOperationID = "", ""
		}
		return c.print(cmd, session)
	}
	start := sub("start MACHINE", "Start a managed Agent Session", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return printStart(cmd, args[0], startFlags)
	})
	var branchFlags agentCLIStart
	branch := sub("branch MACHINE SOURCE_SESSION FORK_OPERATION", "Continue a captured conversation on a ready Fork child", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
		branchFlags.SourceSessionID, branchFlags.ForkOperationID = args[1], args[2]
		return printStart(cmd, args[0], branchFlags)
	})
	branch.Flags().StringVar(&branchFlags.RequestID, "request-id", "", "Stable session creation request ID")
	group.AddCommand(branch)
	agentCLIStartFlags(start, &startFlags)
	start.Flags().IntVar(&startFlags.MaxSteps, "max-steps", 0, "Default step limit for each turn")
	start.Flags().BoolVar(&startFlags.IdleReclaim, "idle-reclaim", false, "Release the Agent process after 60 seconds idle")
	start.Flags().StringVar(&startFlags.RequestID, "request-id", "", "Stable session creation request ID")
	group.AddCommand(start)
	group.AddCommand(sub("start-receipt MACHINE REQUEST", "Read the original Agent Session start receipt", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		path, err := c.machinePath(cmd.Context(), args[0], "/agents/by-request/"+url.PathEscape(args[1]))
		if err != nil {
			return err
		}
		return c.show(cmd, path)
	}))
	group.AddCommand(sub("request SESSION REQUEST", "Read the original message delivery", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.show(cmd, res("agents", args[0])+"/"+res("requests", args[1]))
	}))
	var sendInput agentCLIMessage
	var sendStdin bool
	send := sub("send SESSION [INPUT]", "Send a message to a managed session", cobra.RangeArgs(1, 2), func(cmd *cobra.Command, args []string) error {
		input, err := readAgentCLIInput(cmd, sendInput, args[1:], sendStdin)
		if err != nil {
			return err
		}
		path := res("agents", args[0]) + "/messages"
		var out apitypes.AgentMessage
		if input.RequestID == "" {
			input.RequestID, err = c.agentRequestID(cmd, 0)
			if err != nil {
				return err
			}
		}
		if err := c.postReceipt(cmd, path, input, 0, 0, &out); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Agent message request %s\n", input.RequestID)
			return err
		}
		return c.print(cmd, out)
	})
	agentCLIMessageFlags(send, &sendInput, &sendStdin)
	group.AddCommand(send)
	group.AddCommand(sub("wait SESSION REQUEST", "Wait for the turn associated with a message", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		turn, err := c.waitAgentTurn(cmd.Context(), args[0], args[1])
		if err != nil {
			return err
		}
		return c.print(cmd, turn)
	}))
	var after uint64
	var follow bool
	events := sub("events SESSION", "Read structured events after a sequence cursor", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.watchAgentEvents(cmd, args[0], after, follow)
	})
	events.Flags().Uint64Var(&after, "after-seq", 0, "Resume strictly after this sequence")
	events.Flags().BoolVar(&follow, "follow", false, "Continue observing new events")
	group.AddCommand(events)
	var watchAfter uint64
	watch := sub("watch SESSION", "Follow structured Agent events until the session completes", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.watchAgentEvents(cmd, args[0], watchAfter, true)
	})
	watch.Flags().Uint64Var(&watchAfter, "after-seq", 0, "Resume strictly after this sequence")
	group.AddCommand(watch)
	var target apitypes.AgentInterrupt
	interrupt := sub("interrupt SESSION", "Interrupt the current owned turn by default", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if target.TurnID != "" && target.MessageID != "" || target.ClearQueue && (target.TurnID != "" || target.MessageID != "") {
			return errors.New("select one of --turn, --message or --clear-queue")
		}
		return c.agentChange(cmd, args[0], "interrupt", target)
	})
	interrupt.Flags().StringVar(&target.TurnID, "turn", "", "Interrupt this turn")
	interrupt.Flags().StringVar(&target.MessageID, "message", "", "Withdraw this queued message")
	interrupt.Flags().BoolVar(&target.ClearQueue, "clear-queue", false, "Also cancel pending messages in the session")
	group.AddCommand(interrupt)
	var whenDone bool
	closeCmd := sub("close SESSION", "Close a managed session", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.agentChange(cmd, args[0], "close", map[string]bool{"when_done": whenDone})
	})
	closeCmd.Flags().BoolVar(&whenDone, "when-done", false, "Wait for turns, queued messages and background commands")
	group.AddCommand(closeCmd)
	group.AddCommand(sub("respond SESSION PROVIDER_REQUEST", "Answer a pending harness request with a JSON object on stdin", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		body, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64<<10+1))
		if err != nil {
			return err
		}
		if len(body) > 64<<10 {
			return errors.New("provider response exceeds 64 KiB")
		}
		response, err := jsonBody(string(bytes.TrimSpace(body)))
		if err != nil {
			return err
		}
		return c.agentChange(cmd, args[0], "respond", map[string]any{"provider_request_id": args[1], "response": response})
	}))
	var machineRef, sessionFilter, since string
	runs := sub("runs", "List compact completed turns", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		query := url.Values{}
		if machineRef != "" {
			machine, err := c.machineID(cmd.Context(), machineRef)
			if err != nil {
				return err
			}
			query.Set("machine_id", machine)
		}
		if sessionFilter != "" {
			query.Set("session_id", sessionFilter)
		}
		if since != "" {
			query.Set("since", since)
		}
		path := "agent-runs"
		if len(query) != 0 {
			path += "?" + query.Encode()
		}
		return c.show(cmd, path)
	})
	runs.Flags().StringVar(&machineRef, "machine", "", "Filter by machine")
	runs.Flags().StringVar(&sessionFilter, "session", "", "Filter by Agent session ID")
	runs.Flags().StringVar(&since, "since", "", "Include turns started at or after this RFC3339 time")
	group.AddCommand(runs)
	var runStart agentCLIStart
	var runInput agentCLIMessage
	var runStdin, keep bool
	var reuse string
	run := sub("run MACHINE [INPUT]", "Send a message, wait for the reply and close an owned session", cobra.RangeArgs(1, 2), func(cmd *cobra.Command, args []string) error {
		input, err := readAgentCLIInput(cmd, runInput, args[1:], runStdin)
		if err != nil {
			return err
		}
		return c.runAgentCLI(cmd, args[0], reuse, keep, runStart, input)
	})
	agentCLIStartFlags(run, &runStart)
	agentCLIMessageFlags(run, &runInput, &runStdin)
	run.Flags().StringVar(&runStart.RequestID, "start-request-id", "", "Stable session creation request ID")
	run.Flags().StringVar(&reuse, "session", "", "Reuse a session on the selected machine")
	run.Flags().BoolVar(&keep, "keep", false, "Keep a newly created session open")
	group.AddCommand(run)
	return group
}

func readAgentCLIInput(cmd *cobra.Command, input agentCLIMessage, args []string, stdin bool) (agentCLIMessage, error) {
	if stdin == (len(args) != 0) {
		return input, errors.New("supply INPUT or --stdin")
	}
	if stdin {
		b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64<<10+1))
		if err != nil {
			return input, err
		}
		if len(b) > 64<<10 {
			return input, errors.New("agent input exceeds 64 KiB")
		}
		input.Input = string(b)
	} else {
		input.Input = args[0]
	}
	return input, nil
}

func (c *client) agentRequestID(cmd *cobra.Command, revision int64) (string, error) {
	h, err := c.intent(cmd.Context(), revision)
	return h.Get("Idempotency-Key"), err
}

func (c *client) agentChange(cmd *cobra.Command, session, action string, body any) error {
	var state apitypes.AgentSession
	if err := c.postReceipt(cmd, res("agents", session)+"/"+action, body, 0, 0, &state); err != nil {
		return err
	}
	if !c.jsonOutput {
		state.OperationID, state.ForkOperationID = "", ""
	}
	return c.print(cmd, state)
}

func (c *client) agentStartForCLI(cmd *cobra.Command, machineRef string, start agentCLIStart, wait bool) (apitypes.AgentSession, json.RawMessage, error) {
	var session apitypes.AgentSession
	var raw json.RawMessage
	m, err := c.machine(cmd.Context(), machineRef)
	if err != nil {
		return session, nil, err
	}
	start.ExpectedGeneration = m.Generation
	if start.RequestID == "" {
		start.RequestID, err = c.agentRequestID(cmd, m.Revision)
		if err != nil {
			return session, nil, err
		}
	}
	path := res("machines", m.ID) + "/agents"
	receipt := path + "/by-request/" + url.PathEscape(start.RequestID)
	var original operation
	if err := c.postReceipt(cmd, path, start, m.Revision, m.Generation, &raw); err != nil {
		var failure *apiError
		if !wait || !errors.As(err, &failure) || failure.Detail.Effect != "unknown" ||
			c.get(cmd.Context(), receipt, &session) != nil || session.OperationID == "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "Agent start request %s\n", start.RequestID)
			return session, raw, err
		}
		original.ID = session.OperationID
	} else if err := json.Unmarshal(raw, &original); err != nil || original.ID == "" {
		return session, raw, errors.New("invalid Agent start Operation receipt")
	}
	if !wait {
		return session, raw, nil
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), c.waitTimeout)
	defer cancel()
	var op operation
	err = c.get(ctx, res("operations", original.ID)+"/wait?until=terminal", &op)
	if err == nil && (op.ID != original.ID || !op.terminal()) {
		err = errors.New("invalid Agent start Operation observation")
	}
	if err == nil && (op.State != "succeeded" || op.Effect != "applied") {
		err = fmt.Errorf("Agent session start could not be confirmed (%s, effect %s)", op.status(), op.Effect)
	}
	if err != nil {
		return session, raw, operationObservationError(ctx, original.ID, original.Effect, err)
	}
	err = c.observeAgentCLI(ctx, func() (bool, error) {
		if err := c.get(ctx, receipt, &session); err != nil {
			return false, err
		}
		if session.ID == "" || session.OperationID != original.ID {
			return false, errors.New("Agent start returned a different session receipt")
		}
		switch session.State {
		case "idle", "running":
			return true, nil
		case "closed", "failed":
			return false, fmt.Errorf("Agent session %s (%s)", session.State, session.ErrorCode)
		default:
			return false, nil
		}
	})
	return session, raw, err
}

func (c *client) observeAgentCLI(ctx context.Context, read func() (bool, error)) error {
	tick := time.NewTicker(350 * time.Millisecond)
	defer tick.Stop()
	for {
		done, err := read()
		if err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (c *client) waitAgentTurn(parent context.Context, session, request string) (agentCLITurn, error) {
	ctx, cancel := context.WithTimeout(parent, c.waitTimeout)
	defer cancel()
	path := res("agents", session)
	var turn agentCLITurn
	failures := 0
	err := c.observeAgentCLI(ctx, func() (bool, error) {
		var message apitypes.AgentMessage
		err := c.get(ctx, path+"/"+res("requests", request), &message)
		if err == nil && message.TargetTurnID != "" {
			err = c.get(ctx, path+"/"+res("turns", message.TargetTurnID), &turn)
		}
		if err != nil {
			if ctx.Err() == nil && retryAgentCLIRead(err) && failures < 5 {
				failures++
				return false, nil
			}
			return false, err
		}
		failures = 0
		if message.ErrorCode != "" || message.QueueState == "discarded" || message.QueueState == "cancelled" {
			return false, fmt.Errorf("Agent message %s ended in %s (%s)", request, message.QueueState, message.ErrorCode)
		}
		return turn.FinishReason != "", nil
	})
	return turn, err
}

func retryAgentCLIRead(err error) bool {
	var info *apiError
	return !errors.As(err, &info) || info.Status >= 500 ||
		info.Detail.Code == "SERVICE_NOT_READY" || info.Detail.Code == "OPERATION_IN_PROGRESS"
}

type agentCLIEventPage struct {
	Items []struct {
		Seq  uint64          `json:"seq"`
		Type string          `json:"type"`
		Data json.RawMessage `json:"payload,omitempty"`
		Turn string          `json:"turn_id,omitempty"`
		Time time.Time       `json:"time"`
	} `json:"items"`
	Next     uint64 `json:"next_after_seq"`
	Gap      bool   `json:"gap"`
	Resume   uint64 `json:"resume_after_seq"`
	Complete bool   `json:"complete"`
	Error    *struct {
		Status int `json:"status"`
		apiErrorDetail
	} `json:"error"`
}

func (c *client) watchAgentEvents(cmd *cobra.Command, id string, after uint64, follow bool) error {
	failures := 0
	ctx := cmd.Context()
	headers := http.Header{}
	if follow {
		headers.Set("Accept", "application/x-ndjson")
	}
	retry := func(err error) (bool, error) {
		if follow && ctx.Err() == nil && retryAgentCLIRead(err) && failures < 5 {
			failures++
			return false, nil
		}
		return false, err
	}
	return c.observeAgentCLI(ctx, func() (bool, error) {
		path := res("agents", id) + "/events?after_seq=" + strconv.FormatUint(after, 10)
		resp, err := c.request(ctx, http.MethodGet, path, nil, headers)
		if err != nil {
			return retry(err)
		}
		defer resp.Body.Close()
		decoder := json.NewDecoder(resp.Body)
		for {
			var page agentCLIEventPage
			if err := decoder.Decode(&page); err != nil {
				return retry(err)
			}
			if page.Error != nil {
				return false, &apiError{Status: page.Error.Status, Detail: page.Error.apiErrorDetail}
			}
			initial := after
			if page.Next > initial {
				failures = 0
			}
			if page.Gap {
				if err := c.print(cmd, map[string]any{"gap": true, "resume_after_seq": page.Resume}); err != nil {
					return false, err
				}
				after = page.Resume
			}
			for _, event := range page.Items {
				if event.Seq > after {
					if err := c.print(cmd, event); err != nil {
						return false, err
					}
					after = event.Seq
				}
			}
			if page.Next < after {
				return false, errors.New("Agent event cursor regressed")
			}
			after = page.Next
			if page.Complete || !follow {
				return page.Complete || after == initial, nil
			}
			if resp.Header.Get("Content-Type") != "application/x-ndjson" {
				return false, nil
			}
		}
	})
}

func (c *client) runAgentCLI(cmd *cobra.Command, machineRef, reuse string, keep bool, start agentCLIStart, input agentCLIMessage) error {
	var session apitypes.AgentSession
	if reuse != "" {
		if start != (agentCLIStart{}) {
			return errors.New("a reused Agent Session cannot accept start settings")
		}
		machine, err := c.machineID(cmd.Context(), machineRef)
		if err != nil {
			return err
		}
		if err := c.get(cmd.Context(), res("agents", reuse), &session); err != nil {
			return err
		}
		if session.MachineID != machine {
			return errors.New("the session belongs to a different machine")
		}
	} else {
		var err error
		session, _, err = c.agentStartForCLI(cmd, machineRef, start, true)
		if err != nil {
			return err
		}
	}
	if session.ID == "" {
		return errors.New("missing Agent Session ID")
	}
	var err error
	if input.RequestID == "" {
		input.RequestID, err = c.agentRequestID(cmd, 0)
		if err != nil {
			return err
		}
	}
	path := res("agents", session.ID)
	requestPath := path + "/" + res("requests", input.RequestID)
	var closing apitypes.AgentSession
	finish := func(whenDone, fresh bool) error {
		command := cmd
		if fresh {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), 5*time.Second)
			defer cancel()
			command = &cobra.Command{}
			command.SetContext(ctx)
			command.SetErr(cmd.ErrOrStderr())
		}
		return c.postReceipt(command, path+"/close", map[string]bool{"when_done": whenDone}, 0, 0, &closing)
	}
	var message apitypes.AgentMessage
	err = c.postReceipt(cmd, path+"/messages", input, 0, 0, &message)
	if err != nil {
		var failure *apiError
		if errors.As(err, &failure) && failure.Detail.Effect == "unknown" && c.get(cmd.Context(), requestPath, &message) == nil {
			err = nil
		}
	}
	var turn agentCLITurn
	if err == nil {
		turn, err = c.waitAgentTurn(cmd.Context(), session.ID, input.RequestID)
	}
	if err != nil {
		if reuse == "" && !keep {
			_ = finish(false, true)
		} else if errors.Is(cmd.Context().Err(), context.Canceled) {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), 5*time.Second)
			defer cancel()
			if c.get(ctx, requestPath, &message) == nil && message.ID != "" && message.Delivery != "joined" {
				var target apitypes.AgentSession
				command := &cobra.Command{}
				command.SetContext(ctx)
				command.SetErr(cmd.ErrOrStderr())
				_ = c.postReceipt(command, path+"/interrupt", map[string]string{"message_id": message.ID}, 0, 0, &target)
			}
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "Agent message request %s\n", input.RequestID)
		return err
	}
	result := map[string]any{"session_id": session.ID, "machine_id": session.MachineID, "harness": session.Harness, "model": session.Model, "reason": turn.FinishReason, "operation_id": session.OperationID,
		"request_id": input.RequestID, "turn": turn, "reply": turn.LastReply, "kept": keep || reuse != ""}
	if !c.jsonOutput {
		delete(result, "operation_id")
	}
	if !keep && reuse == "" {
		if err := finish(true, false); err != nil {
			result["kept"], result["close_error"] = true, err.Error()
		}
	}
	result["closes_when_done"], result["background"] = closing.CloseWhenDone && closing.State != "closed", closing.BackgroundCount
	if turn.Error != "" {
		result["error"] = turn.Error
	}
	if c.jsonOutput {
		return c.print(cmd, result)
	}
	if turn.LastReply != "" {
		fmt.Fprintln(cmd.OutOrStdout(), turn.LastReply)
	}
	if closeErr, ok := result["close_error"]; ok {
		fmt.Fprintf(cmd.ErrOrStderr(), "The session is still open: %v\n", closeErr)
	}
	if turn.FinishReason != "done" {
		return fmt.Errorf("agent turn ended (%s): %s", turn.FinishReason, turn.Error)
	}
	return nil
}
