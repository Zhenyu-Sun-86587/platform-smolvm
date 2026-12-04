package agents

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	acpRelease        = "1.5.18"
	acpCurrentRelease = "1.5.24"
	acpBinaryEnv      = "SANDBOX_AGY_BINARY"
	// ACPProfileEnv identifies the private HOME selected for an M03 account.
	ACPProfileEnv = "SANDBOX_AGENT_SESSION_AGY_PROFILE"
)

type acpSessionCapabilities struct {
	Resume       *struct{} `json:"resume"`
	Close        *struct{} `json:"close"`
	SystemPrompt *struct{} `json:"systemPrompt"`
}

type acpCapabilities struct {
	LoadSession bool                   `json:"loadSession"`
	Sessions    acpSessionCapabilities `json:"sessionCapabilities"`
	Meta        struct {
		Antigravity struct {
			SystemPrompt struct {
				Append bool `json:"append"`
			} `json:"systemPrompt"`
		} `json:"antigravity"`
	} `json:"_meta"`
}

type acpChoice struct {
	Value   string      `json:"value"`
	Options []acpChoice `json:"options"`
}

type acpConfigOption struct {
	ID           string          `json:"id"`
	Category     string          `json:"category"`
	Type         string          `json:"type"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      []acpChoice     `json:"options"`
}

func (o acpConfigOption) current() string {
	var value string
	_ = json.Unmarshal(o.CurrentValue, &value)
	return value
}

func (o acpConfigOption) values() []string {
	var values []string
	for _, option := range o.Options {
		if option.Value != "" {
			values = append(values, option.Value)
		}
		for _, choice := range option.Options {
			if choice.Value != "" {
				values = append(values, choice.Value)
			}
		}
	}
	return values
}

type acpSessionResult struct {
	ID      string            `json:"sessionId"`
	Options []acpConfigOption `json:"configOptions"`
	Models  struct {
		Current string `json:"currentModelId"`
		List    []struct {
			ID string `json:"modelId"`
		} `json:"availableModels"`
	} `json:"models"`
}

type acpHarness struct {
	cfg          Config
	version      string
	mu           sync.Mutex
	closeOnce    sync.Once
	transport    *acpTransport
	events       chan harnessEvent
	exited       bool
	sessionID    string
	capabilities acpCapabilities
	prompt       *acpPrompt
	requests     map[string]acpProviderRequest
	tools        map[string]string
}

func acpEnv(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		name, value, _ := strings.Cut(env[i], "=")
		if name == key {
			return value
		}
	}
	return ""
}

func acpBinary(env []string) (string, error) {
	if path := acpEnv(env, acpBinaryEnv); path != "" {
		if !filepath.IsAbs(path) {
			return "", errors.New("Antigravity binary override must be absolute")
		}
		return path, nil
	}
	return exec.LookPath("agy")
}

func acpVersion(ctx context.Context, binary string, env []string) (string, error) {
	command := exec.CommandContext(ctx, binary, "--version")
	command.Env = []string{"PATH=" + acpEnv(env, "PATH"), "LC_ALL=C"}
	output, err := command.Output()
	if err != nil {
		return "", err
	}
	version := strings.TrimSpace(string(output))
	if len(version) > 96 || strings.ContainsAny(version, " \t\r\n") {
		return "", errors.New("Antigravity CLI returned an invalid version")
	}
	return version, nil
}

func setupACPProfile(env []string) error {
	profile := acpEnv(env, ACPProfileEnv)
	if profile == "" {
		return nil
	}
	if profile != acpEnv(env, "HOME") || !filepath.IsAbs(profile) || filepath.Clean(profile) != profile || profile == "/" {
		return errors.New("Antigravity managed profile is invalid")
	}
	if acpEnv(env, "GEMINI_API_KEY") == "" {
		return failure("AUTH_REQUIRED", "Antigravity managed profile requires a Gemini API key")
	}
	dir := filepath.Join(profile, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// Several sessions can initialize the same managed account. Install a
	// complete file atomically and preserve any existing account settings.
	settings := filepath.Join(dir, "settings.json")
	if _, err := os.Lstat(settings); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temp, err := os.CreateTemp(dir, ".sandbox-settings-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.WriteString("{\"modelProvider\":\"gemini\"}\n")
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Link(temp.Name(), settings); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func startACPHarness(ctx context.Context, cfg Config, env []string) (*acpHarness, string, error) {
	binary, err := acpBinary(env)
	if err != nil {
		return nil, "", failure("CAPABILITY_UNSUPPORTED", "Antigravity CLI is unavailable")
	}
	probe, cancel := context.WithTimeout(ctx, appRequestLimit)
	defer cancel()
	version, err := acpVersion(probe, binary, env)
	if err != nil || version != acpRelease && version != acpCurrentRelease {
		return nil, version, failure("CAPABILITY_UNSUPPORTED", "installed Antigravity release has no verified managed ACP schema")
	}
	if err := setupACPProfile(env); err != nil {
		return nil, version, err
	}
	if profile := acpEnv(env, ACPProfileEnv); profile != "" {
		env = append([]string(nil), env...)
		env = append(env, "XDG_CONFIG_HOME="+filepath.Join(profile, ".config"),
			"XDG_CACHE_HOME="+filepath.Join(profile, ".cache"),
			"XDG_DATA_HOME="+filepath.Join(profile, ".local", "share"),
			"XDG_STATE_HOME="+filepath.Join(profile, ".local", "state"))
	}
	h := &acpHarness{cfg: cfg, version: version, events: make(chan harnessEvent, 1024),
		requests: make(map[string]acpProviderRequest), tools: make(map[string]string)}
	h.mu.Lock()
	h.transport, err = openACPTransport(ctx, binary, cfg.Cwd, env, h.receive, h.disconnected)
	h.mu.Unlock()
	if err != nil {
		return nil, version, failure("CAPABILITY_UNSUPPORTED", "could not start Antigravity ACP")
	}
	return h, version, nil
}

func openACPHarness(ctx context.Context, cfg Config, env []string) (managedHarness, error) {
	if cfg.Boundary != nil {
		return nil, failure("CAPABILITY_UNSUPPORTED", "Antigravity ACP has no verified completed-history fork")
	}
	h, _, err := startACPHarness(ctx, cfg, env)
	if err != nil {
		return nil, err
	}
	return h, nil
}

func discoverACPHarness(ctx context.Context, env []string) HarnessDescriptor {
	result := HarnessDescriptor{Harness: "antigravity"}
	cwd, err := os.MkdirTemp("", "sandbox-agy-discovery-")
	if err != nil {
		result.Reason = "could not create an Antigravity discovery workspace"
		return result
	}
	defer os.RemoveAll(cwd)
	h, version, err := startACPHarness(ctx, Config{Cwd: cwd}, env)
	result.InstalledVersion = version
	if err != nil {
		var refusal *RPCError
		if errors.As(err, &refusal) {
			result.Reason = refusal.Message
		} else {
			result.Reason = "could not prepare the Antigravity profile"
		}
		return result
	}
	defer h.Close()
	session, err := h.Initialize(ctx, "")
	result = session.Descriptor
	if err != nil {
		var refusal *RPCError
		if errors.As(err, &refusal) {
			result.Reason = refusal.Message
		} else {
			result.Reason = "Antigravity ACP discovery did not complete"
		}
	}
	return result
}

func (h *acpHarness) Initialize(ctx context.Context, savedID string) (harnessSession, error) {
	result := harnessSession{Descriptor: HarnessDescriptor{Harness: "antigravity", InstalledVersion: h.version}, MaxSteps: true}
	desc := &result.Descriptor
	var init struct {
		Version      int             `json:"protocolVersion"`
		Capabilities acpCapabilities `json:"agentCapabilities"`
		Agent        struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"agentInfo"`
		AuthMethods []struct {
			ID string `json:"id"`
		} `json:"authMethods"`
	}
	err := h.transport.request(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientInfo":         map[string]string{"name": "sandbox-agent-session", "version": "1.0.0"},
		"clientCapabilities": map[string]any{"elicitation": map[string]any{"form": struct{}{}}},
	}, &init)
	if err != nil {
		return result, err
	}
	if init.Version != 1 || init.Agent.Name != "Antigravity ACP Server" || init.Agent.Version != h.version {
		return result, failure("CAPABILITY_UNSUPPORTED", "Antigravity did not negotiate the verified ACP protocol")
	}
	desc.ProtocolRevision = "acp-v1"
	desc.RootPermissionMode = "provider_policy"
	for _, method := range init.AuthMethods {
		if method.ID != "" {
			desc.AuthModes = append(desc.AuthModes, method.ID)
		}
	}
	h.mu.Lock()
	h.capabilities = init.Capabilities
	h.mu.Unlock()

	opened, err := h.openSession(ctx, savedID, init.Capabilities)
	if err != nil {
		if acpErrorCode(err, -32000) {
			desc.AuthState = "auth_required"
			return result, failure("AUTH_REQUIRED", "Antigravity ACP requires authentication")
		}
		if acpErrorCode(err, -32002) {
			return result, failure("NOT_FOUND", "Antigravity ACP could not reopen the saved session")
		}
		return result, err
	}
	if savedID != "" {
		if opened.ID != "" && opened.ID != savedID {
			return result, errors.New("Antigravity ACP returned a different saved session")
		}
		opened.ID = savedID
	}
	if opened.ID == "" {
		return result, errors.New("Antigravity ACP did not return a session identity")
	}
	h.mu.Lock()
	h.sessionID = opened.ID
	h.mu.Unlock()

	desc.AuthState = "provider_configured"
	result.ProviderSessionID = opened.ID
	opened, err = h.applyModelOptions(ctx, opened)
	if err != nil {
		return result, err
	}
	result.Model, result.Effort, desc.Models = opened.catalog()
	desc.Available = true
	return result, nil
}

func (h *acpHarness) openSession(ctx context.Context, savedID string, capabilities acpCapabilities) (acpSessionResult, error) {
	var result acpSessionResult
	params := map[string]any{"cwd": h.cfg.Cwd, "mcpServers": []any{}}
	if instructions := h.cfg.Instructions; instructions != "" {
		switch {
		case capabilities.Sessions.SystemPrompt != nil:
			params["systemPrompt"] = map[string]any{"mode": "append", "content": []acpContent{{Type: "text", Text: instructions}}}
		case capabilities.Meta.Antigravity.SystemPrompt.Append:
			params["_meta"] = map[string]any{"antigravity": map[string]any{
				"systemPrompt": map[string]string{"append": instructions},
			}}
		default:
			return result, failure("CAPABILITY_UNSUPPORTED", "Antigravity ACP did not advertise system instructions")
		}
	}
	if savedID == "" {
		err := h.transport.request(ctx, "session/new", params, &result)
		return result, err
	}
	params["sessionId"] = savedID
	if capabilities.Sessions.Resume != nil {
		err := h.transport.request(ctx, "session/resume", params, &result)
		if !acpErrorCode(err, -32601) || !capabilities.LoadSession {
			return result, err
		}
	}
	if !capabilities.LoadSession {
		return result, failure("CAPABILITY_UNSUPPORTED", "Antigravity ACP did not advertise session recovery")
	}
	err := h.transport.request(ctx, "session/load", params, &result)
	return result, err
}

func (r acpSessionResult) option(category string) acpConfigOption {
	for _, option := range r.Options {
		if option.Type == "select" && option.ID != "" && (option.Category == category || option.Category == "" && option.ID == category) {
			return option
		}
	}
	return acpConfigOption{}
}

func (r acpSessionResult) catalog() (string, string, []Model) {
	model, thought := r.option("model"), r.option("thought_level")
	current, effort := model.current(), thought.current()
	var models []Model
	for _, id := range model.values() {
		entry := Model{ID: id, Default: id == current}
		if entry.Default && thought.ID != "" {
			entry.Efforts, entry.DefaultEffort = thought.values(), effort
		} else {
			// The pinned ACP release also publishes full model IDs with
			// effort suffixes. Read only variants in the returned catalog.
			for _, available := range r.Models.List {
				level, ok := strings.CutPrefix(available.ID, id+"-")
				if !ok {
					continue
				}
				switch level {
				case "low", "medium", "high", "xhigh", "max":
					entry.Efforts = append(entry.Efforts, level)
				}
			}
		}
		models = append(models, entry)
	}
	// Some ACP v1 clients receive the older list of full model IDs.
	if model.ID == "" {
		current = r.Models.Current
		for _, available := range r.Models.List {
			if available.ID != "" {
				models = append(models, Model{ID: available.ID, Default: available.ID == current})
			}
		}
	}
	return current, effort, models
}

func (h *acpHarness) applyModelOptions(ctx context.Context, result acpSessionResult) (acpSessionResult, error) {
	for _, setting := range []struct{ category, requested string }{
		{"model", h.cfg.Model}, {"thought_level", h.cfg.Effort},
	} {
		if setting.requested == "" {
			continue
		}
		option := result.option(setting.category)
		if setting.category == "model" && option.ID == "" && result.Models.Current == setting.requested {
			// Older ACP catalogs confirm their current model without exposing
			// a selector. A resumed session needs no mutation in that case.
			continue
		}
		if option.ID == "" {
			return result, failure("CAPABILITY_UNSUPPORTED", "Antigravity ACP did not advertise the requested configuration selector")
		}
		if option.current() == setting.requested {
			continue
		}
		found := false
		for _, value := range option.values() {
			if value == setting.requested {
				found = true
				break
			}
		}
		if !found {
			return result, failure("INVALID_REQUEST", "Antigravity ACP did not offer the requested "+setting.category)
		}
		var reply acpSessionResult
		if err := h.transport.request(ctx, "session/set_config_option", map[string]string{
			"sessionId": result.ID, "configId": option.ID, "value": setting.requested,
		}, &reply); err != nil {
			return result, err
		}
		if reply.option(setting.category).current() != setting.requested {
			return result, failure("CAPABILITY_UNSUPPORTED", "Antigravity ACP did not confirm the requested "+setting.category)
		}
		result.Options = reply.Options
	}
	return result, nil
}

func (h *acpHarness) Events() <-chan harnessEvent { return h.events }

func (h *acpHarness) Close() {
	h.closeOnce.Do(func() {
		h.mu.Lock()
		id, canClose := h.sessionID, h.capabilities.Sessions.Close != nil
		h.mu.Unlock()
		if id != "" && canClose {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = h.transport.request(ctx, "session/close", map[string]string{"sessionId": id}, nil)
			cancel()
		}
		h.transport.stop()
	})
}

func (h *acpHarness) disconnected() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.exited = true
	close(h.events)
}
