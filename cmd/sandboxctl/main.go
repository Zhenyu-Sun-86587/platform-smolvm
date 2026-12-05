package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/brand"
	"sandbox-platform/internal/buildinfo"
	"sandbox-platform/internal/placement"
)

type client struct {
	origin, token, caFile, certSHA256, username  string
	profileName, configDir, organization         string
	useProfiles, explicitOrigin, explicitProfile bool
	jsonOutput, noWait                           bool
	strictResult                                 bool
	waitTimeout                                  time.Duration
	epoch, key                                   string
	revision, generation                         int64
	http                                         *http.Client
	base                                         *url.URL
}

type apiError struct {
	Status   int
	ExitCode int
	Detail   apiErrorDetail
}

func (e *apiError) Error() string {
	s := e.Detail.Message
	if s == "" {
		s = http.StatusText(e.Status)
	}
	if e.Detail.Code != "" {
		s = e.Detail.Code + ": " + s
	}
	if e.Detail.Capability != "" && e.Detail.ReasonCode != "" {
		s += " (" + e.Detail.ReasonCode + ")"
	}
	if e.Detail.OperationID != "" {
		s += " (operation " + e.Detail.OperationID + ")"
	}
	for _, candidate := range e.Detail.Candidates {
		route := candidate.WorkerID
		if candidate.RuntimeInstanceID != "" {
			route += "/" + candidate.RuntimeInstanceID
		}
		s += "\n  " + route + ": " + candidate.Reason
	}
	return s
}

type operation struct {
	ID          string          `json:"operation_id"`
	State       string          `json:"state"`
	Kind        string          `json:"kind"`
	Stage       string          `json:"stage"`
	Effect      string          `json:"effect"`
	Result      json.RawMessage `json:"result"`
	MachineID   string          `json:"machine_id"`
	MachineName string          `json:"machine_name"`
	CreatedAt   string          `json:"created_at"`
	UpdatedAt   string          `json:"updated_at"`
}

func (o operation) terminal() bool {
	switch o.State {
	case "succeeded", "failed", "cancelled", "recovery_required":
		return true
	default:
		return false
	}
}

type machine struct {
	Name       string `json:"name"`
	BootMode   string `json:"boot_mode"`
	PowerState string `json:"power_state"`
	ID         string `json:"machine_id"`
	Revision   int64  `json:"revision"`
	Generation int64  `json:"binding_generation"`
}

func (m machine) displayName(ref string) string {
	return cmp.Or(m.Name, strings.TrimPrefix(ref, "name:"))
}

type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", e) }

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	root, cli := rootCommand()
	if cli.useGuestDefaults(guestReleaseReceipt) {
		root.SetArgs(guestShortcutArgs(root, os.Args[1:]))
	}
	if err := root.ExecuteContext(ctx); err != nil {
		os.Exit(reportError(root.ErrOrStderr(), cli.jsonOutput, err))
	}
}

func reportError(w io.Writer, jsonOutput bool, err error) int {
	var remoteExit exitStatus
	if errors.As(err, &remoteExit) {
		return int(remoteExit)
	}
	code := 1
	var failure *apiError
	if errors.As(err, &failure) {
		if failure.ExitCode != 0 {
			code = failure.ExitCode
		}
		if jsonOutput {
			response := struct {
				Status int            `json:"status,omitempty"`
				Error  apiErrorDetail `json:"error"`
			}{failure.Status, failure.Detail}
			_ = json.NewEncoder(w).Encode(response)
			return code
		}
	}
	if jsonOutput {
		_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErrorDetail{Code: "CLI_ERROR", Message: err.Error()}})
	} else {
		message := err.Error()
		id := ""
		if failure != nil {
			id = failure.Detail.OperationID
			if failure.Detail.Code == "OPERATION_WAIT_TIMEOUT" {
				message = "Timed out waiting for the operation. Check its current status before retrying."
			}
		}
		_, _ = fmt.Fprintln(w, operationText(message, id))
	}
	return code
}

func rootCommand() (*cobra.Command, *client) {
	api := &client{useProfiles: true, explicitOrigin: os.Getenv("SANDBOX_URL") != "", explicitProfile: os.Getenv("SANDBOX_PROFILE") != ""}
	origin := os.Getenv("SANDBOX_URL")
	if origin == "" {
		origin = "https://127.0.0.1:8443"
	}
	root := &cobra.Command{Use: brand.Command, Short: "Manage " + brand.Name + " workspaces", Version: buildinfo.Version, SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().StringVar(&api.origin, "url", origin, "Platform URL (SANDBOX_URL)")
	root.PersistentFlags().StringVar(&api.token, "token", os.Getenv("SANDBOX_TOKEN"), "Platform access token (prefer SANDBOX_TOKEN)")
	root.PersistentFlags().StringVar(&api.caFile, "ca-file", os.Getenv("SANDBOX_CA_FILE"), "Additional trusted server CA PEM file")
	root.PersistentFlags().StringVar(&api.certSHA256, "cert-sha256", "", "Pin the exact HTTPS leaf certificate (lowercase SHA-256)")
	profile := os.Getenv("SANDBOX_PROFILE")
	if profile == "" {
		profile = "default"
	}
	root.PersistentFlags().StringVar(&api.profileName, "profile", profile, "Saved Platform profile (SANDBOX_PROFILE)")
	root.PersistentFlags().StringVar(&api.organization, "organization", os.Getenv("SANDBOX_ORGANIZATION"), "Organization for this command (SANDBOX_ORGANIZATION)")
	root.PersistentFlags().StringVar(&api.configDir, "config-dir", os.Getenv("SANDBOXCTL_CONFIG_DIR"), "Local profile directory")
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		api.explicitOrigin = api.explicitOrigin || cmd.Flags().Changed("url")
		api.explicitProfile = api.explicitProfile || cmd.Flags().Changed("profile")
		if api.certSHA256 != "" {
			_, err := decodeCertPin(api.certSHA256)
			return err
		}
		return nil
	}
	root.PersistentFlags().BoolVar(&api.jsonOutput, "json", false, "Write compact JSON where applicable")
	root.PersistentFlags().BoolVar(&api.noWait, "no-wait", false, "Print operations as soon as they are accepted")
	root.PersistentFlags().BoolVar(&api.strictResult, "strict-result", false, "Return nonzero for partial or unknown operation effects")
	root.PersistentFlags().DurationVar(&api.waitTimeout, "wait-timeout", 3*time.Minute, "Maximum time to observe an operation")
	root.PersistentFlags().StringVar(&api.epoch, "control-epoch", "", "Original control epoch for replaying a mutation")
	root.PersistentFlags().StringVar(&api.key, "idempotency-key", "", "Idempotency key for the mutation")
	root.PersistentFlags().Int64Var(&api.revision, "revision", 0, "Original resource revision for a replay or explicit update")
	root.PersistentFlags().Int64Var(&api.generation, "generation", 0, "Original machine generation for a replay")
	root.AddCommand(api.organizations())
	root.AddCommand(api.workers(), api.machines(), api.tasks(), api.operations(), api.snapshots(), api.volumes(), api.services(),
		api.files(), api.fileV2CopyCommand(), api.leases(), api.desktops(), api.credentials(), api.templates(), api.settings(), api.lifecyclePolicy(), api.events(),
		api.exec(), api.execs(), api.ssh(), api.sshConfig(), api.sshHostKey(), api.sshProxy(), api.portForward(),
		api.login(false), api.login(true), api.deviceLogout(), api.managedAliasCommand(true), api.managedAliasCommand(false), missingSSHAlias())
	profiles := api.list("runtime-profiles", "runtime-profiles", false)
	profiles.Short = "List registered runtime profiles and bundle references"
	networks := api.networks()
	root.AddCommand(profiles, networks, sub("metrics", "Read system metrics for the reported runtime scope", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		return api.show(cmd, "system/metrics")
	}))
	root.AddCommand(api.mcpCommand())
	root.AddCommand(api.backups())
	root.AddCommand(api.guestCommand())
	root.AddCommand(api.ingressCommand())
	authCommands := &cobra.Command{Use: "auth", Short: "Sign in, pair a server, sign out, or inspect saved credentials"}
	authCommands.AddCommand(api.login(false), api.login(true), api.deviceLogout(), api.statusCommand())
	composio := api.composioCommand()
	composio.Hidden = true
	authCommands.AddCommand(composio)
	root.AddCommand(authCommands)
	root.AddCommand(api.providerAccounts(), api.personalAccountCommand())
	root.AddCommand(api.agentSessions(), api.quickFork(), api.machinePower("start"), api.machinePower("stop"), api.rebootMachine(), api.rollbackCommand(true))
	root.AddCommand(api.automationCommand())
	root.AddCommand(api.environmentCommands()...)
	registerLocalCommands(root)
	root.AddCommand(deployCommand(newDeployObserver))
	root.AddCommand(api.profileStatus(), api.statusCommand(), api.menuBarCommand(), api.daemonCommand(), api.localBridgeCommand(), api.clientInstallCommand())
	api.addInteractiveShell(root)
	root.AddCommand(api.createMachine(), api.listMachines(), api.deleteMachine(), api.configCommand(), api.clientUpgradeCommand(), versionCommand(), completionsCommand())
	root.AddCommand(api.installSSHAliasesCommand(), api.uninstallSSHAliasesCommand())
	organizeHelp(root)
	api.registerClientCompletion(root)
	return root, api
}

func (c *client) setup() error {
	if c.http != nil {
		return nil
	}
	if c.useProfiles {
		if err := c.applyProfile(); err != nil {
			return err
		}
	}
	base, err := platformOrigin(c.origin)
	if err != nil {
		return err
	}
	c.origin = base.String()
	if c.token == "" {
		return errors.New("run pock login or provide a platform token through SANDBOX_TOKEN or --token")
	}
	if c.epoch != "" && c.key == "" || c.epoch == "" && c.key != "" {
		return errors.New("provide --control-epoch and --idempotency-key together")
	}
	httpClient, err := platformHTTPClient(base, c.caFile, c.certSHA256)
	if err != nil {
		return err
	}
	c.base, c.http = base, httpClient
	return nil
}

func (c *client) endpoint(path string) (*url.URL, error) {
	if err := c.setup(); err != nil {
		return nil, err
	}
	rel, err := url.Parse(path)
	if err != nil || rel.IsAbs() || rel.Host != "" || strings.HasPrefix(rel.Path, "/") {
		return nil, errors.New("expected a relative platform API path")
	}
	for _, part := range strings.Split(rel.Path, "/") {
		if part == "." || part == ".." {
			return nil, errors.New("invalid path segment")
		}
	}
	out := *rel
	out.Scheme, out.Host = c.base.Scheme, c.base.Host
	out.Path, out.RawPath = "/v1/"+rel.Path, "/v1/"+rel.EscapedPath()
	return &out, nil
}

func (c *client) request(ctx context.Context, method, path string, body io.Reader, headers http.Header) (*http.Response, error) {
	endpoint, err := c.endpoint(path)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return nil, err
	}
	for key, values := range headers {
		if key == "Content-Length" && len(values) == 1 {
			req.ContentLength, err = strconv.ParseInt(values[0], 10, 64)
			if err != nil {
				return nil, err
			}
			continue
		}
		req.Header[key] = values
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.organization != "" {
		req.Header.Set("X-Sandbox-Organization", c.organization)
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
	default:
		// The idempotency key is for explicit receipt recovery. Prevent the
		// transport from rewinding or resending a mutation after transmission.
		req.GetBody = nil
		if req.Body == nil || req.Body == http.NoBody {
			req.Body = io.NopCloser(bytes.NewReader(nil))
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, readAPIError(resp)
	}
	return resp, nil
}

func readAPIError(resp *http.Response) *apiError {
	var envelope struct {
		Error apiErrorDetail `json:"error"`
	}
	api := &apiError{Status: resp.StatusCode}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope); err == nil {
		api.Detail = envelope.Error
	}
	return api
}

type apiErrorDetail = struct {
	Candidates  []placement.Rejection `json:"candidates,omitempty"`
	RequestID   string                `json:"request_id,omitempty"`
	Code        string                `json:"code"`
	Message     string                `json:"message"`
	OperationID string                `json:"operation_id"`
	SnapshotID  string                `json:"snapshot_id,omitempty"`
	ExecID      string                `json:"exec_id,omitempty"`
	Effect      string                `json:"effect"`
	Retry       string                `json:"retry"`
	Capability  string                `json:"capability,omitempty"`
	ReasonCode  string                `json:"reason_code,omitempty"`
	Stage       string                `json:"stage,omitempty"`
	Scope       string                `json:"scope,omitempty"`
	Intent      *mutationIntent       `json:"intent,omitempty"`
}

type mutationIntent struct {
	ControlEpoch   string `json:"control_epoch"`
	IdempotencyKey string `json:"idempotency_key"`
	Revision       int64  `json:"revision,omitempty"`
	Generation     int64  `json:"generation,omitempty"`
	Method         string `json:"method"`
	Path           string `json:"path"`
}

func (c *client) get(ctx context.Context, path string, dest any) error {
	resp, err := c.request(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(dest)
}

func (c *client) print(cmd *cobra.Command, v any) error {
	encoder := json.NewEncoder(cmd.OutOrStdout())
	if !c.jsonOutput {
		encoder.SetIndent("", "  ")
	}
	return encoder.Encode(v)
}

func (c *client) show(cmd *cobra.Command, path string) error {
	var raw json.RawMessage
	if err := c.get(cmd.Context(), path, &raw); err != nil {
		return err
	}
	return c.printManagementResult(cmd, raw)
}

func (c *client) intent(ctx context.Context, rev int64) (http.Header, error) {
	if err := c.setup(); err != nil {
		return nil, err
	}
	epoch, key := c.epoch, c.key
	if epoch == "" {
		var status struct {
			Epoch string `json:"control_epoch"`
		}
		if err := c.get(ctx, "control", &status); err != nil {
			return nil, err
		}
		epoch = status.Epoch
	}
	if key == "" {
		var entropy [16]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return nil, err
		}
		key = hex.EncodeToString(entropy[:])
	}
	h := make(http.Header)
	h.Set("If-Control-Epoch", epoch)
	h.Set("Idempotency-Key", key)
	if c.revision > 0 {
		rev = c.revision
	}
	if rev > 0 {
		h.Set("If-Match", fmt.Sprintf("\"%d\"", rev))
	}
	return h, nil
}

func (c *client) postReceipt(cmd *cobra.Command, path string, payload any, revision, generation int64, output any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	headers, err := c.intent(cmd.Context(), revision)
	if err != nil {
		return err
	}
	headers.Set("Content-Type", "application/json")
	resp, err := c.request(cmd.Context(), http.MethodPost, path, bytes.NewReader(body), headers)
	if err != nil {
		return c.mutationError(cmd, http.MethodPost, path, headers, generation, err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(output); err != nil {
		return c.mutationError(cmd, http.MethodPost, path, headers, generation, err)
	}
	return nil
}

func (c *client) mutation(cmd *cobra.Command, method, path string, payload any, rev int64) error {
	return c.mutationUntil(cmd, method, path, payload, rev, "terminal", nil)
}

func (c *client) mutationUntil(cmd *cobra.Command, method, path string, payload any, rev int64, until string, summary *operationSummary) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	headers, err := c.intent(cmd.Context(), rev)
	if err != nil {
		return err
	}
	headers.Set("Content-Type", "application/json")
	var request struct {
		ExpectedGeneration int64 `json:"expected_generation"`
	}
	_ = json.Unmarshal(raw, &request)
	return c.writeUntil(cmd, method, path, bytes.NewReader(raw), headers, request.ExpectedGeneration, until, summary)
}

func (c *client) write(cmd *cobra.Command, method, path string, body io.Reader, headers http.Header, generation int64) error {
	return c.writeUntil(cmd, method, path, body, headers, generation, "terminal", nil)
}

func (c *client) writeUntil(cmd *cobra.Command, method, path string, body io.Reader, headers http.Header, generation int64, until string, summary *operationSummary) error {
	resp, err := c.request(cmd.Context(), method, path, body, headers)
	if err != nil {
		return c.mutationError(cmd, method, path, headers, generation, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	var raw json.RawMessage
	if err = json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return c.mutationError(cmd, method, path, headers, generation, err)
	}
	if c.jsonOutput {
		summary = nil
	}
	var op operation
	if err := json.Unmarshal(raw, &op); err == nil && op.ID != "" {
		if op.terminal() {
			return c.operationResult(cmd, raw, op, !c.noWait || c.strictResult, summary)
		}
		if c.noWait {
			if op.State == "" {
				op.State = "queued"
			}
			return c.printOperation(cmd, cmd.OutOrStdout(), raw, op, summary)
		}
		if op.State != "" {
			if !c.jsonOutput && summary == nil {
				fmt.Fprintln(cmd.ErrOrStderr(), op.displayAction()+" in progress…")
			}
			return c.waitOperation(cmd, op.ID, op.Effect, until, summary)
		}
		if summary == nil {
			return c.printOperation(cmd, cmd.OutOrStdout(), raw, op, nil)
		}
	}
	if summary != nil {
		return c.mutationError(cmd, method, path, headers, generation, errors.New("invalid operation receipt"))
	}
	return c.printManagementResult(cmd, raw)
}

func (c *client) mutationError(cmd *cobra.Command, method, path string, headers http.Header, generation int64, err error) error {
	var upstream *apiError
	received := errors.As(err, &upstream)
	if received && upstream.Detail.Effect != "unknown" && (upstream.Status < 500 || upstream.Detail.Effect == "none") {
		return err
	}
	failure := &apiError{Detail: apiErrorDetail{
		Code: "OUTCOME_UNKNOWN", Message: "could not verify the mutation response: " + err.Error(),
		Effect: "unknown", Retry: "verify_original_intent",
	}}
	if received && upstream.Detail.Code != "" {
		*failure = *upstream
		failure.Detail.Effect = "unknown"
		if failure.Detail.Retry == "" {
			failure.Detail.Retry = "verify_original_intent"
		}
	}
	revision, _ := strconv.ParseInt(strings.Trim(headers.Get("If-Match"), `"`), 10, 64)
	failure.Detail.Intent = &mutationIntent{
		ControlEpoch: headers.Get("If-Control-Epoch"), IdempotencyKey: headers.Get("Idempotency-Key"),
		Revision: revision, Generation: generation, Method: method, Path: path,
	}
	if !c.jsonOutput {
		c.printIntent(cmd, headers, generation)
		fmt.Fprintf(cmd.ErrOrStderr(), "Original mutation target %s %s\n", method, operationText(path, ""))
	}
	return failure
}

func (c *client) printIntent(cmd *cobra.Command, h http.Header, generation int64) {
	flags := ""
	if revision := h.Get("If-Match"); revision != "" {
		flags = " --revision " + strings.Trim(revision, `"`)
	}
	if generation > 0 {
		flags += " --generation " + strconv.FormatInt(generation, 10)
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Mutation intent --control-epoch %s --idempotency-key %s%s\n",
		shellWord(h.Get("If-Control-Epoch")), shellWord(h.Get("Idempotency-Key")), flags)
}

func shellWord(value string) string {
	if value != "" && strings.IndexFunc(value, func(r rune) bool {
		return !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-.+:/", r)
	}) == -1 {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func (c *client) operationResult(cmd *cobra.Command, raw json.RawMessage, op operation, check bool, summary *operationSummary) error {
	out := cmd.OutOrStdout()
	if !op.complete() {
		out = cmd.ErrOrStderr()
	}
	if err := c.printOperation(cmd, out, raw, op, summary); err != nil {
		return err
	}
	c.refreshAliasesAfterOperation(cmd, op)
	if check && (op.State != "succeeded" || c.strictResult && (op.Effect == "partial" || op.Effect == "unknown")) {
		return exitStatus(1)
	}
	return nil
}

func (c *client) refreshAliasesAfterOperation(cmd *cobra.Command, op operation) {
	if op.State != "succeeded" {
		return
	}
	switch op.Kind {
	case "create", "fork", "branch", "independent_fork", "fork_batch", "clone", "restore", "vm_restore", "delete", "configure":
		c.refreshSSHAliases(cmd)
	}
}

func (c *client) wait(cmd *cobra.Command, id string) error {
	return c.waitOperation(cmd, id, "", "terminal", nil)
}

func (c *client) waitOperation(cmd *cobra.Command, id, effect, until string, summary *operationSummary) error {
	raw, op, err := c.observeOperation(cmd.Context(), id, effect, until)
	if err != nil {
		return err
	}
	if op.terminal() {
		return c.operationResult(cmd, raw, op, true, summary)
	}
	return c.printOperation(cmd, cmd.OutOrStdout(), raw, op, summary)
}

func (c *client) observeOperation(ctx context.Context, id, effect, until string) (json.RawMessage, operation, error) {
	ctx, cancel := context.WithTimeout(ctx, c.waitTimeout)
	defer cancel()
	var raw json.RawMessage
	var op operation
	if err := c.get(ctx, res("operations", id)+"/wait?until="+until, &raw); err != nil {
		return nil, op, operationObservationError(ctx, id, effect, err)
	}
	if err := json.Unmarshal(raw, &op); err != nil {
		return nil, op, operationObservationError(ctx, id, effect, err)
	}
	if op.ID != id || !(op.terminal() || until == "target_available" && migrationTargetAvailable(op)) {
		return nil, op, operationObservationError(ctx, id, effect, errors.New("invalid operation observation"))
	}
	return raw, op, nil
}

func operationObservationError(ctx context.Context, id, effect string, err error) error {
	if effect == "" || effect == "none" {
		effect = "unknown"
	}
	failure := &apiError{Detail: apiErrorDetail{
		Code: "OPERATION_OBSERVE_FAILED", Message: "could not observe the operation", OperationID: id,
		Effect: effect, Retry: "poll_operation",
	}}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		failure.ExitCode = 124
		failure.Detail.Code = "OPERATION_WAIT_TIMEOUT"
		failure.Detail.Message = "wait deadline exceeded; use operations wait to resume observing"
		return failure
	}
	var upstream *apiError
	if errors.As(err, &upstream) {
		// Observation can fail independently of the operation.
		failure.Status = upstream.Status
		failure.Detail.Code = upstream.Detail.Code
		failure.Detail.Message = upstream.Detail.Message
	} else {
		failure.Detail.Message += ": " + err.Error()
	}
	return failure
}

func res(kind, id string) string {
	return kind + "/" + url.PathEscape(id)
}

func (c *client) machine(ctx context.Context, ref string) (machine, error) {
	id, err := c.machineID(ctx, ref)
	if err != nil {
		return machine{}, err
	}
	if c.revision > 0 && c.generation > 0 {
		return machine{ID: id, Revision: c.revision, Generation: c.generation}, nil
	}
	return c.readMachine(ctx, id)
}

func (c *client) readMachine(ctx context.Context, id string) (machine, error) {
	var m machine
	if err := c.get(ctx, res("machines", id), &m); err != nil {
		return machine{}, err
	}
	if m.ID != id {
		return machine{}, errors.New("platform returned a different machine ID")
	}
	if c.generation > 0 {
		m.Generation = c.generation
	}
	return m, nil
}
