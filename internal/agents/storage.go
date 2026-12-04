package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const eventReplayLimit = 4096

type diskState struct {
	Session          Session                 `json:"session"`
	BindingNonce     string                  `json:"binding_nonce,omitempty"`
	Messages         map[string]*Message     `json:"messages"`
	Turns            map[string]*Turn        `json:"turns"`
	Queue            []string                `json:"queue,omitempty"`
	Tools            map[string]toolActivity `json:"tools,omitempty"`
	InterruptReason  string                  `json:"interrupt_reason,omitempty"`
	Instructions     string                  `json:"instructions,omitempty"`
	UnverifiedBranch bool                    `json:"unverified_branch,omitempty"`
}

type toolActivity struct {
	TurnID     string `json:"turn_id"`
	ProcessID  string `json:"process_id,omitempty"`
	Background bool   `json:"background,omitempty"`
}

func atomicJSON(path string, v any) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".agent-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(v)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func readJSON(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewDecoder(f).Decode(v)
}

func directory(id string) string { return filepath.Join(StateDir, id) }

func eventPath(dir string, seq uint64) string {
	return filepath.Join(dir, "events", fmt.Sprintf("%020d.json", seq))
}

func load(dir string) (diskState, error) {
	var state diskState
	if err := readJSON(filepath.Join(dir, "session.json"), &state); err != nil {
		return state, err
	}
	if state.Messages == nil {
		state.Messages = map[string]*Message{}
	}
	if state.Turns == nil {
		state.Turns = map[string]*Turn{}
	}
	if state.Tools == nil {
		state.Tools = map[string]toolActivity{}
	}
	return state, nil
}

func (a *adapter) record(kind, localTurn string, payload any) {
	a.state.Session.LastSeq++
	event := Event{Seq: a.state.Session.LastSeq, Time: time.Now().UTC(), Type: kind, TurnID: localTurn}
	if payload != nil {
		event.Payload, _ = json.Marshal(payload)
	}
	a.pending = append(a.pending, event)
}

func (a *adapter) persist() error {
	if a.fatal != nil {
		return a.fatal
	}
	a.maintainIdleTimer()
	a.state.Session.UpdatedAt = time.Now().UTC()
	a.state.Session.Queued = len(a.state.Queue)
	a.state.Session.BackgroundCount = len(a.state.Tools)
	active := a.state.Session.ActiveTurn != "" || len(a.state.Queue) > 0 || len(a.state.Tools) > 0 || a.state.Session.State == "starting" || a.state.Session.State == "unknown"
	if err := writeTaskActivity(a.dir, active); err != nil {
		a.fatal = err
		a.stop()
		return err
	}
	for _, event := range a.pending {
		if err := atomicJSON(eventPath(a.dir, event.Seq), event); err != nil {
			a.fatal = err
			a.stop()
			return err
		}
	}
	if err := atomicJSON(filepath.Join(a.dir, "session.json"), &a.state); err != nil {
		a.fatal = err
		a.stop()
		return err
	}
	if len(a.pending) != 0 {
		close(a.eventsChanged)
		a.eventsChanged = make(chan struct{})
		a.pending = a.pending[:0]
	}
	return nil
}

type taskActivity struct {
	PID  int  `json:"pid"`
	Busy bool `json:"busy"`
}

func writeTaskActivity(dir string, busy bool) error {
	path := filepath.Join(dir, "activity.json")
	var last taskActivity
	current := taskActivity{PID: os.Getpid(), Busy: busy}
	if readJSON(path, &last) == nil && last == current {
		return nil
	}
	return atomicJSON(path, current)
}

func (s *diskState) view(dir string, r Request) (Response, error) {
	switch r.Method {
	case "snapshot":
		if s.UnverifiedBranch {
			return Response{}, failure("CAPABILITY_NOT_VERIFIED", "Harness has no verified exact branch for the completed conversation")
		}
		fallthrough
	case "status":
		view := s.Session
		return Response{Session: &view}, nil
	case "request":
		message := s.Messages[r.RequestID]
		if message == nil {
			return Response{}, failure("NOT_FOUND", "Agent message request is unknown")
		}
		reply := *message
		reply.Input = ""
		return Response{Message: &reply}, nil
	case "turn":
		t := s.Turns[r.TurnID]
		if t == nil {
			return Response{}, failure("NOT_FOUND", "Agent turn is unknown")
		}
		copy := *t
		copy.MessageIDs = append([]string(nil), t.MessageIDs...)
		return Response{Turn: &copy}, nil
	case "events":
		return s.events(dir, r)
	case "summaries":
		sums := []Summary{}
		limit := r.Limit
		if limit <= 0 || limit > 128 {
			limit = 128
		}
		for ordinal := 1; ordinal <= len(s.Turns) && len(sums) < limit; ordinal++ {
			id := fmt.Sprintf("turn_%d", ordinal)
			turn := s.Turns[id]
			if turn != nil && turn.FinishedAt != nil && uint64(ordinal) > r.AfterSeq {
				sums = append(sums, Summary{Ordinal: uint64(ordinal), SessionID: s.Session.ID, MachineID: s.Session.MachineID,
					TurnID: id, Harness: s.Session.Harness, Model: s.Session.Model, FinishedAt: *turn.FinishedAt,
					FinishReason: turn.FinishReason, DurationMS: turn.FinishedAt.Sub(turn.StartedAt).Milliseconds(),
					Usage: s.summaryUsage(turn), HasError: turn.Error != ""})
			}
		}
		return Response{Summaries: sums}, nil
	default:
		return Response{}, failure("INVALID_REQUEST", "unknown Agent Session method")
	}
}

// Keep the provider's cumulative and last-request counters in the turn and
// event journals. Run summaries publish a turn delta when both boundaries
// are available.
func (s *diskState) summaryUsage(turn *Turn) json.RawMessage {
	if s.Session.Harness == "claude" || s.Session.Harness == "antigravity" {
		var values map[string]json.RawMessage
		_ = json.Unmarshal(turn.Usage, &values)
		counters := make(map[string]uint64)
		for _, key := range []string{"total_tokens", "input_tokens", "cached_input_tokens",
			"cache_write_input_tokens", "output_tokens", "reasoning_output_tokens"} {
			var value *uint64
			if json.Unmarshal(values[key], &value) == nil && value != nil {
				counters[key] = *value
			}
		}
		if len(counters) == 0 {
			return nil
		}
		raw, _ := json.Marshal(counters)
		return raw
	}
	readTotal := func(raw json.RawMessage) map[string]uint64 {
		var usage struct {
			Total map[string]uint64 `json:"total"`
		}
		if json.Unmarshal(raw, &usage) != nil {
			return nil
		}
		return usage.Total
	}
	total := readTotal(turn.Usage)
	if len(total) == 0 {
		return nil
	}
	var prior map[string]uint64
	if turn.Ordinal > 1 {
		previous := s.Turns[fmt.Sprintf("turn_%d", turn.Ordinal-1)]
		if previous == nil {
			return nil
		}
		prior = readTotal(previous.Usage)
		if len(prior) == 0 {
			return nil
		}
	} else if s.Session.OriginBoundary != nil {
		return nil
	}
	fields := map[string]string{
		"totalTokens": "total_tokens", "inputTokens": "input_tokens", "cachedInputTokens": "cached_input_tokens",
		"cacheWriteInputTokens": "cache_write_input_tokens", "outputTokens": "output_tokens", "reasoningOutputTokens": "reasoning_output_tokens",
	}
	delta := map[string]uint64{}
	for provider, name := range fields {
		after, exists := total[provider]
		if !exists {
			continue
		}
		before, known := prior[provider]
		if !known && prior != nil || after < before {
			continue
		}
		delta[name] = after - before
	}
	if len(delta) == 0 {
		return nil
	}
	raw, _ := json.Marshal(delta)
	return raw
}

func (s *diskState) events(dir string, r Request) (Response, error) {
	last := s.Session.LastSeq
	retained := uint64(1)
	if last >= eventReplayLimit {
		retained = last - eventReplayLimit + 1
	}
	page := EventPage{Events: []Event{}, RetainedFrom: retained, ResumeAfter: r.AfterSeq, LastSeq: last}
	if r.AfterSeq < retained-1 {
		page.Gap = true
		page.ResumeAfter = retained - 1
	}
	if page.ResumeAfter < last {
		limit := r.Limit
		if limit <= 0 || limit > 128 {
			limit = 128
		}
		size := 0
		for seq := page.ResumeAfter + 1; seq <= last && len(page.Events) < limit; seq++ {
			var event Event
			if err := readJSON(eventPath(dir, seq), &event); err != nil || event.Seq != seq {
				return Response{}, errors.Join(errors.New("Agent event journal is incomplete"), err)
			}
			size += len(event.Payload) + 256
			if size > maxDocument/4 && len(page.Events) > 0 {
				break
			}
			page.Events = append(page.Events, event)
			page.ResumeAfter = seq
		}
	}
	session := s.Session
	return Response{Session: &session, Events: page.Events, EventPage: &page}, nil
}
