package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestBoxdAgentInterruptArguments(t *testing.T) {
	for _, test := range []struct {
		options []string
		body    map[string]any
	}{
		{nil, map[string]any{}},
		{[]string{"--turn", "turn_2"}, map[string]any{"turn_id": "turn_2"}},
		{[]string{"--message", "message"}, map[string]any{"message_id": "message"}},
		{[]string{"--clear-queue"}, map[string]any{"clear_queue": true}},
	} {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/control" {
				fmt.Fprint(w, `{"control_epoch":"fixture"}`)
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); r.Method != "POST" || r.URL.Path != "/v1/agents/session/interrupt" ||
				err != nil || !reflect.DeepEqual(test.body, body) {
				t.Errorf("unexpected %s %s body %v, %v", r.Method, r.URL, body, err)
			}
			fmt.Fprint(w, `{"session_id":"session"}`)
		})
		_, stderr, code := runCLI(t, handler, append([]string{"--json", "agent", "interrupt", "session"}, test.options...), nil)
		if code != 0 {
			t.Fatalf("%v returned %d: %s", test.options, code, stderr)
		}
	}
}

func TestBoxdAgentHistoryFilters(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/v1/agent-runs" || query.Get("session_id") != "session" || query.Get("since") != "2026-12-04T12:00:00+08:00" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, `{"items":[],"next_cursor":""}`)
	})
	_, stderr, code := runCLI(t, handler, []string{"--json", "agent", "runs", "--session", "session", "--since", "2026-12-04T12:00:00+08:00"}, nil)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
}

func TestBoxdAgentWatchStreamsAndReconnects(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/x-ndjson" {
			t.Error("missing Agent stream format")
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		switch r.URL.Query().Get("after_seq") {
		case "1":
			fmt.Fprintln(w, `{"gap":true,"resume_after_seq":2,"items":[{"seq":3,"type":"message.delta"}],"next_after_seq":3}`)
			w.(http.Flusher).Flush()
			fmt.Fprintln(w, `{"items":[{"seq":4,"type":"message.delta"}],"next_after_seq":4}`)
		case "4":
			fmt.Fprintln(w, `{"items":[{"seq":5,"type":"turn.finished"}],"next_after_seq":5,"complete":true}`)
		default:
			t.Errorf("unexpected resume %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	out, stderr, code := runCLI(t, handler, []string{"--json", "agent", "watch", "session", "--after-seq", "1"}, nil)
	if code != 0 || !strings.Contains(out, `"resume_after_seq":2`) || !strings.Contains(out, `"seq":5`) {
		t.Fatalf("exit %d: %s, output %s", code, stderr, out)
	}
}

func TestBoxdAgentSubscriptionCommands(t *testing.T) {
	polls := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if r.Method != "GET" {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/control":
			fmt.Fprint(w, `{"control_epoch":"fixture"}`)
		case "POST /v1/agent-accounts/codex/start":
			if body["method"] != "device_code" {
				t.Errorf("unexpected Codex method: %v", body)
			}
			fmt.Fprint(w, `{"flow_id":"flow","user_code":"FIXTURE","verification_uri":"https://example.invalid/device"}`)
		case "POST /v1/agent-accounts/claude-code/start", "POST /v1/agent-accounts/antigravity/start":
			if body["method"] != "oauth_pkce" {
				t.Errorf("unexpected authorization method: %v", body)
			}
			fmt.Fprint(w, `{"flow_id":"flow","authorize_url":"https://example.invalid/authorize"}`)
		case "POST /v1/agent-accounts/codex/poll":
			polls++
			if body["flow_id"] != "flow" {
				t.Errorf("unexpected flow: %v", body)
			}
			if polls == 1 {
				w.WriteHeader(202)
				fmt.Fprint(w, `{"status":"pending","interval":1}`)
			} else {
				fmt.Fprint(w, `{"provider":"codex","connected":true}`)
			}
		case "POST /v1/agent-accounts/claude-code/complete", "POST /v1/agent-accounts/antigravity/complete":
			if body["code"] != "fixture-code" || body["flow_id"] != "flow" {
				t.Errorf("missing completion data: %v", body)
			}
			fmt.Fprint(w, `{"connected":true}`)
		case "GET /v1/agent-accounts":
			fmt.Fprint(w, `{"items":[{"provider":"claude-code","connected":true},{"provider":"codex","connected":false}]}`)
		case "DELETE /v1/agent-accounts/claude-code":
			fmt.Fprint(w, `{"provider":"claude-code","disconnected":true}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	})
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"start", "codex"}, "FIXTURE"},
		{[]string{"start", "claude"}, "authorize_url"},
		{[]string{"start", "antigravity"}, "authorize_url"},
		{[]string{"wait", "codex", "flow"}, `"connected":true`},
		{[]string{"complete", "claude", "flow"}, `"connected":true`},
		{[]string{"complete", "antigravity", "flow"}, `"connected":true`},
		{[]string{"status", "claude"}, `"provider":"claude-code"`},
		{[]string{"revoke", "claude"}, `"disconnected":true`},
	} {
		out, stderr, code := runCLI(t, handler, append([]string{"--json", "agent", "login"}, test.args...), strings.NewReader("fixture-code\n"))
		if code != 0 || !strings.Contains(out, test.want) {
			t.Fatalf("%v exit=%d stdout=%q stderr=%q", test.args, code, out, stderr)
		}
	}
	if polls != 2 {
		t.Fatalf("unexpected polls: %d", polls)
	}
}

func TestAgentMultiAccountCLI(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method != "GET" {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/control":
			fmt.Fprint(w, `{"control_epoch":"fixture"}`)
		case "GET /v1/agent-accounts":
			fmt.Fprint(w, `{"items":[{"provider":"codex","connected":true,"account_count":2,"default_account_id":"agacct_1"}]}`)
		case "POST /v1/agent-accounts/codex/complete":
			if body["method"] != "import" || body["label"] != "Work" {
				t.Errorf("unexpected import body: %v", body)
			}
			fmt.Fprint(w, `{"provider":"codex","connected":true,"account_count":2}`)
		case "PATCH /v1/agent-accounts/codex/agacct_2":
			fmt.Fprint(w, `{"provider":"codex","default_account_id":"agacct_2"}`)
		case "POST /v1/agent-accounts/codex/agacct_2/sync":
			fmt.Fprint(w, `{"provider":"codex","account_id":"agacct_2","results":[{"machine_id":"m_1","synced":true}]}`)
		case "DELETE /v1/agent-accounts/codex/agacct_2":
			fmt.Fprint(w, `{"provider":"codex","account_id":"agacct_2","disconnected":true}`)
		case "GET /v1/machines/m_1/agent-auth":
			fmt.Fprint(w, `{"machine_id":"m_1","items":[{"provider":"codex","assignment_mode":"account","assigned_account_id":"agacct_2","synced":true}]}`)
		case "PUT /v1/machines/m_1/agent-auth/codex":
			if body["mode"] != "account" || body["account_id"] != "agacct_2" {
				t.Errorf("unexpected assign body: %v", body)
			}
			fmt.Fprint(w, `{"machine_id":"m_1","items":[{"provider":"codex","assignment_mode":"account","assigned_account_id":"agacct_2","synced":true}]}`)
		case "POST /v1/machines/m_1/agent-auth/sync":
			fmt.Fprint(w, `{"machine_id":"m_1","items":[{"provider":"codex","synced":true}]}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	})
	for _, tc := range []struct {
		args  []string
		stdin string
		want  string
	}{
		{[]string{"list"}, "", `"account_count":2`},
		{[]string{"list", "codex"}, "", `"default_account_id":"agacct_1"`},
		{[]string{"import", "codex", "--label", "Work"}, `{"access_token":"tok"}`, `"account_count":2`},
		{[]string{"set-default", "codex", "agacct_2"}, "", `"default_account_id":"agacct_2"`},
		{[]string{"rename", "codex", "agacct_2", "Team"}, "", `"default_account_id":"agacct_2"`},
		{[]string{"deploy", "codex", "agacct_2", "--machine", "m_1"}, "", `"account_id":"agacct_2"`},
		{[]string{"machine-status", "m_1"}, "", `"assigned_account_id":"agacct_2"`},
		{[]string{"assign", "m_1", "codex", "--account", "agacct_2"}, "", `"assigned_account_id":"agacct_2"`},
		{[]string{"sync", "m_1", "--provider", "codex", "--account", "agacct_2"}, "", `"synced":true`},
		{[]string{"revoke", "codex", "--account", "agacct_2"}, "", `"disconnected":true`},
	} {
		out, stderr, code := runCLI(t, handler, append([]string{"--json", "agent", "login"}, tc.args...), strings.NewReader(tc.stdin))
		if code != 0 || !strings.Contains(out, tc.want) {
			t.Fatalf("%v exit=%d stdout=%q stderr=%q", tc.args, code, out, stderr)
		}
	}
}
