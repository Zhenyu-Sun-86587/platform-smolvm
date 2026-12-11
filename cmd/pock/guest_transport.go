package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const guestRelayAuthority = "guest-relay"
const defaultGuestRelayPort = 6001

type guestCredentialSelector struct {
	Action    string `json:"action,omitempty"`
	Target    string `json:"target_machine_id,omitempty"`
	Operation string `json:"operation_id,omitempty"`
	Session   string `json:"session_id,omitempty"`
	Grant     string `json:"grant_id,omitempty"`
}

type guestRelayCredential struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// guestRelayTransport obtains bearer tokens inside the trusted transport. It
// retries reads after stale execution credentials and leaves mutation intent
// and receipt recovery to the normal sandboxctl operation handling.
type guestRelayTransport struct {
	wire http.RoundTripper

	mu    sync.Mutex
	cache map[guestCredentialSelector]guestRelayCredential
}

func (t *guestRelayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "http" || req.URL.Host != guestRelayAuthority {
		return nil, errors.New("invalid Guest relay authority")
	}
	copy := req.Clone(req.Context())
	copy.Header.Del("Authorization")
	selector := guestCredentialFor(copy)
	copy.Header.Del("X-Guest-Target-Machine")
	copy.Header.Del(guestBridgeGrantHeader)
	copy.Header.Del(guestBridgeProofHeader)
	if selector.Action == guestBridgeAction {
		if proof := os.Getenv(guestBridgeProofEnv); proof != "" {
			copy.Header.Set(guestBridgeProofHeader, proof)
		}
	}
	if selector == (guestCredentialSelector{}) {
		return t.wire.RoundTrip(copy)
	}
	token, rejected, err := t.credential(copy, selector, false)
	if err != nil || rejected != nil {
		return rejected, err
	}
	copy.Header.Set("Authorization", "Bearer "+token)
	response, err := t.wire.RoundTrip(copy)
	if err != nil || response.StatusCode != http.StatusUnauthorized || copy.Method != http.MethodGet {
		return response, err
	}
	_ = response.Body.Close()
	token, rejected, err = t.credential(copy, selector, true)
	if err != nil || rejected != nil {
		return rejected, err
	}
	copy.Header.Set("Authorization", "Bearer "+token)
	return t.wire.RoundTrip(copy)
}

func (t *guestRelayTransport) credential(req *http.Request, selector guestCredentialSelector, fresh bool) (string, *http.Response, error) {
	now := time.Now()
	t.mu.Lock()
	cached := t.cache[selector]
	t.mu.Unlock()
	if !fresh && cached.ExpiresAt.After(now.Add(2*time.Second)) {
		return cached.Token, nil, nil
	}
	body, err := json.Marshal(selector)
	if err != nil {
		return "", nil, err
	}
	issue, err := http.NewRequestWithContext(req.Context(), http.MethodPost, "http://"+guestRelayAuthority+"/v1/guest/credential", bytes.NewReader(body))
	if err != nil {
		return "", nil, err
	}
	issue.GetBody = nil
	issue.Header.Set("Content-Type", "application/json")
	response, err := t.wire.RoundTrip(issue)
	if err != nil {
		return "", nil, err
	}
	if response.StatusCode != http.StatusOK {
		return "", response, nil
	}
	defer response.Body.Close()
	var minted guestRelayCredential
	if err := json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&minted); err != nil {
		return "", nil, err
	}
	if len(minted.Token) != 47 || !strings.HasPrefix(minted.Token, "sbg_") || !minted.ExpiresAt.After(time.Now()) {
		return "", nil, errors.New("Guest relay returned an invalid credential")
	}
	t.mu.Lock()
	if len(t.cache) >= 64 {
		clear(t.cache)
	}
	t.cache[selector] = minted
	t.mu.Unlock()
	return minted.Token, nil, nil
}

func guestCredentialFor(req *http.Request) guestCredentialSelector {
	resource, rest, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/v1/"), "/")
	target, suffix, _ := strings.Cut(rest, "/")
	switch resource {
	case "guest":
		if target == "tools" {
			return guestCredentialSelector{Action: "automation.run"}
		}
		if target == "ingress" && strings.HasPrefix(suffix, "raw/") && req.Method == http.MethodPut {
			return guestCredentialSelector{Action: "machine.ingress.publish"}
		}
		if target == "local-bridge" {
			return guestCredentialSelector{Action: guestBridgeAction, Grant: req.Header.Get(guestBridgeGrantHeader)}
		}
		if target == "self-delete" && suffix == "" && req.Method == http.MethodPost {
			return guestCredentialSelector{Action: "machine.delete", Target: req.Header.Get("X-Guest-Target-Machine")}
		}
	case "automations", "automation-runs":
		return guestCredentialSelector{Action: "automation.run"}
	case "machines":
		switch {
		case suffix == "automations/run" || strings.HasPrefix(suffix, "automation-runs/by-request/"):
			return guestCredentialSelector{Action: "automation.run", Target: target}
		case target == "" && req.Method == http.MethodPost:
			return guestCredentialSelector{Action: "machine.create"}
		case target == "":
			return guestCredentialSelector{Action: "machine.list"}
		case suffix == "" && req.Method == http.MethodDelete || suffix == "stop" && req.Method == http.MethodPost:
			return guestCredentialSelector{Action: "machine.delete", Target: target}
		case suffix == "" || suffix == "wait" && req.Method == http.MethodGet:
			return guestCredentialSelector{Action: "machine.read", Target: target}
		case suffix == "forks" || suffix == "fork-batches":
			return guestCredentialSelector{Action: "machine.fork", Target: target}
		case suffix == "agent-harnesses" || suffix == "agents" || strings.HasPrefix(suffix, "agents/by-request/"):
			return guestCredentialSelector{Action: "agent.session", Target: target}
		case suffix == "exec":
			return guestCredentialSelector{Action: "machine.exec", Target: target}
		case suffix == "tasks":
			return guestCredentialSelector{Action: "machine.task", Target: target}
		case suffix == "files" || suffix == "files/list" || strings.HasPrefix(suffix, "files/v2/"):
			return guestCredentialSelector{Action: "machine.files", Target: target}
		}
	case "tasks":
		return guestCredentialSelector{Action: "machine.task", Target: req.Header.Get("X-Guest-Target-Machine")}
	case "agents":
		return guestCredentialSelector{Action: "agent.session", Session: target}
	case "agent-runs":
		return guestCredentialSelector{Action: "agent.session", Target: req.URL.Query().Get("machine_id")}
	case "operations":
		return guestCredentialSelector{Operation: target}
	}
	return guestCredentialSelector{}
}
