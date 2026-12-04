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
