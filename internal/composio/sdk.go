package composio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// SDKProvider runs the pinned server-only Node worker. Credentials enter
// through stdin and are excluded from arguments, environment and errors.
type SDKProvider struct {
	Node    string
	Script  string
	BaseURL string
}

type ProviderError struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	LogID  string `json:"logID"`
}

func (e *ProviderError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("Composio SDK returned HTTP %d", e.Status)
	}
	return ErrProviderUnavailable.Error()
}

func validBaseURL(raw string) bool {
	base, err := url.Parse(raw)
	return err == nil && base.Hostname() != "" && base.User == nil && base.RawQuery == "" && base.Fragment == "" && (base.Scheme == "https" || base.Scheme == "http" && net.ParseIP(base.Hostname()).IsLoopback())
}

func (p SDKProvider) Invoke(ctx context.Context, apiKey []byte, operation string, input, output any) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	node := p.Node
	if node == "" {
		node = "node"
	}
	if !filepath.IsAbs(p.Script) {
		return ErrProviderUnavailable
	}
	allowLoopbackHTTP := false
	if p.BaseURL != "" {
		if !validBaseURL(p.BaseURL) {
			return ErrProviderUnavailable
		}
		allowLoopbackHTTP = strings.HasPrefix(p.BaseURL, "http://")
	}
	data, err := json.Marshal(struct {
		Operation string `json:"operation"`
		Key       string `json:"apiKey"`
		BaseURL   string `json:"baseURL,omitempty"`
		Input     any    `json:"input"`
	}{operation, string(apiKey), p.BaseURL, input})
	if err != nil {
		return err
	}
	defer clear(data)
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, node, p.Script)
	command.Stdin = bytes.NewReader(data)
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "COMPOSIO_") && !strings.HasPrefix(value, "NODE_OPTIONS=") {
			command.Env = append(command.Env, value)
		}
	}
	command.Env = append(command.Env, "COMPOSIO_LOG_LEVEL=error")
	if allowLoopbackHTTP {
		command.Env = append(command.Env, "COMPOSIO_ALLOW_INSECURE_HTTP=1")
	}
	var stdout limitedSDKOutput
	command.Stdout = &stdout
	if err := command.Start(); err != nil {
		return ErrProviderUnavailable
	}
	err = command.Wait()
	defer clear(stdout.Bytes())
	if err != nil || stdout.overflow {
		return ErrOutcomeUnknown
	}
	var response struct {
		Result json.RawMessage `json:"result"`
		Error  *ProviderError  `json:"error"`
	}
	if json.Unmarshal(stdout.Bytes(), &response) != nil {
		return ErrOutcomeUnknown
	}
	if response.Error != nil {
		return response.Error
	}
	if len(response.Result) == 0 {
		return ErrOutcomeUnknown
	}
	if output != nil && json.Unmarshal(response.Result, output) != nil {
		return ErrOutcomeUnknown
	}
	return nil
}

type limitedSDKOutput struct {
	bytes.Buffer
	overflow bool
}

func (o *limitedSDKOutput) Write(p []byte) (int, error) {
	const maxOutput = 20 << 20
	if o.Len()+len(p) > maxOutput {
		o.overflow = true
		return 0, errors.New("Composio SDK output exceeded limit")
	}
	return o.Buffer.Write(p)
}
