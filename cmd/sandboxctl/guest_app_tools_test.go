package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/composio/api"
)

func TestGuestRunDiscoversInspectsAndInvokesAppTools(t *testing.T) {
	const token = "sbg_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	executions := 0
	wire := guestBridgeTestWire(func(r *http.Request) (*http.Response, error) {
		reply := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		switch r.URL.Path {
		case "/v1/guest/credential":
			var selector guestCredentialSelector
			if err := json.NewDecoder(r.Body).Decode(&selector); err != nil || selector.Action != "automation.run" ||
				selector.Target != "" || r.Header.Get("Authorization") != "" {
				t.Fatalf("wrong tool credential request: %+v (%v)", selector, err)
			}
			return reply(200, fmt.Sprintf(`{"token":%q,"expires_at":%q}`, token, time.Now().Add(time.Minute).Format(time.RFC3339)))
		case "/v1/control":
			return reply(200, `{"control_epoch":"epoch"}`)
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Fatal("tool request did not carry the attested credential")
		}
		switch r.URL.Path {
		case "/v1/guest/tools/bindings":
			return reply(200, `{"toolkits":["github"]}`)
		case "/v1/guest/tools/catalogue":
			if r.URL.Query().Get("toolkit") == "slack" {
				return reply(409, `{"error":{"code":"COMPOSIO_REAUTH_REQUIRED","message":"Ask the machine owner to run sandboxctl auth composio bind m_tools slack CONNECTION."}}`)
			}
			return reply(200, `{"tools":[{"slug":"GITHUB_READ","toolkit":"github","name":"Read item","schema_hash":"schema","input_schema":{"type":"object","required":["itemName"],"properties":{"itemName":{"type":"string","description":"Name of item"}}}}]}`)
		case "/v1/guest/tools/GITHUB_READ/execute":
			executions++
			var call api.ToolCall
			if err := json.NewDecoder(r.Body).Decode(&call); err != nil || call.Connection != "" ||
				call.Toolkit != "github" || call.SchemaHash != "schema" || string(call.Arguments) != `{"itemName":"fixture"}` {
				t.Fatalf("wrong tool call: %+v (%v)", call, err)
			}
			return reply(200, `{"id":"direct-tool-run","state":"completed","data":{"matched":true}}`)
		default:
			return nil, fmt.Errorf("wrong tool route %s %s", r.Method, r.URL)
		}
	})
	guest := &client{base: &url.URL{Scheme: "http", Host: guestRelayAuthority},
		http: &http.Client{Transport: &guestRelayTransport{wire: wire, cache: make(map[guestCredentialSelector]guestRelayCredential)}}}
	for _, fixture := range []struct {
		args []string
		want string
		fail bool
	}{
		{[]string{"tools", "search", "read"}, "GITHUB_READ", false},
		{[]string{"tools", "tool", "github", "GITHUB_READ", "--help"}, "--item-name", false},
		{[]string{"tools", "tool", "github", "GITHUB_READ", "--item-name", "fixture"}, "matched", false},
		{[]string{"tools", "list", "--toolkit", "slack"}, "composio bind m_tools slack", true},
	} {
		cmd := guest.guestAutomationCommand()
		cmd.SetArgs(fixture.args)
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		err := cmd.ExecuteContext(t.Context())
		if fixture.fail && err != nil {
			output.WriteString(err.Error())
		}
		if (err != nil) != fixture.fail || !strings.Contains(output.String(), fixture.want) {
			t.Fatalf("%v returned %s (%v)", fixture.args, &output, err)
		}
	}
	if executions != 1 {
		t.Fatalf("expected one execution, got %d", executions)
	}
}
