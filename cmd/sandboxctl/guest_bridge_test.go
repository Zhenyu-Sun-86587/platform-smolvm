package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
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

func TestGuestBridgeDevicesShowsUnboundSource(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		path   string
		source string
		want   string
	}{
		{name: "unbound-guest", path: guestBridgePath, want: "Source Unbound"},
		{name: "bound-guest", path: guestBridgePath, source: "dev_source", want: "Source device dev_source"},
		{name: "management", path: bridgePath},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			wire := guestBridgeTestWire(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v1/"+scenario.path+"/devices" {
					t.Fatalf("unexpected device route %q", r.URL.Path)
				}
				payload, err := json.Marshal(bridgeDeviceList{
					Devices: []bridgeDevice{}, DefaultDevice: "dev_default", SourceDeviceID: scenario.source,
				})
				if err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payload))}, nil
			})
			cli := &client{base: &url.URL{Scheme: "http", Host: "guest-relay"}, http: &http.Client{Transport: wire}}
			command := cli.bridgeDevicesCommand(scenario.path)
			var output bytes.Buffer
			command.SetOut(&output)
			if err := command.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "Default device dev_default") {
				t.Fatalf("missing selected default device: %q", &output)
			}
			if scenario.want == "" && strings.Contains(output.String(), "Source") ||
				scenario.want != "" && !strings.Contains(output.String(), scenario.want) {
				t.Fatalf("unexpected source output: %q", &output)
			}
		})
	}
}
