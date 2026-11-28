package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type guestBridgeTestWire func(*http.Request) (*http.Response, error)

func (send guestBridgeTestWire) RoundTrip(r *http.Request) (*http.Response, error) {
	return send(r)
}

func TestGuestBridgeTransportUsesScopedGrantAndAttestedPath(t *testing.T) {
	const proof = "stream.fixture-proof"
	const grant = "grant_fixture"
	const token = "sbg_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	t.Setenv(guestBridgeProofEnv, proof)
	var calls int
	wire := guestBridgeTestWire(func(r *http.Request) (*http.Response, error) {
		calls++
		response := &http.Response{StatusCode: 200, Body: http.NoBody}
		if r.Header.Get(guestBridgeGrantHeader) != "" {
			t.Fatal("internal grant selector leaked onto the wire")
		}
		switch r.URL.Path {
		case "/v1/guest/credential":
			var selector guestCredentialSelector
			if err := json.NewDecoder(r.Body).Decode(&selector); err != nil || selector.Action != guestBridgeAction || selector.Grant != grant {
				t.Fatalf("wrong mint selector: %+v %v", selector, err)
			}
			if r.Header.Get(guestBridgeProofHeader) != "" {
				t.Fatal("proof was sent to the credential route")
			}
			raw, err := json.Marshal(guestRelayCredential{Token: token, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			response.Body = io.NopCloser(strings.NewReader(string(raw)))
		case "/v1/guest/local-bridge/requests/br_f1726196afd377f753cf06ac6133fb05/receipt":
			if r.Header.Get(guestBridgeProofHeader) != proof || r.Header.Get("Authorization") != "Bearer "+token {
				t.Fatal("receipt did not carry both the opaque proof and the scoped credential")
			}
		case "/v1/guest/identity":
			if r.Header.Get(guestBridgeProofHeader) != "" || r.Header.Get("Authorization") != "" {
				t.Fatal("bridge proof or credential leaked to a different route")
			}
		default:
			t.Fatalf("unexpected Guest path %q", r.URL.Path)
		}
		return response, nil
	})
	transport := guestRelayTransport{wire: wire, cache: make(map[guestCredentialSelector]guestRelayCredential)}
	for _, path := range []string{"/v1/guest/local-bridge/requests/br_f1726196afd377f753cf06ac6133fb05/receipt", "/v1/guest/identity"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://guest-relay"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(guestBridgeGrantHeader, grant)
		req.Header.Set(guestBridgeProofHeader, "raw-wire-forgery")
		req.Header.Set("Authorization", "Bearer should-not-be-sent")
		res, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	if calls != 3 {
		t.Fatalf("used %d Guest wire requests", calls)
	}
}
