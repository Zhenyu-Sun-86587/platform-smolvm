package platformapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

func TestGuestBridgeStreamSourceRequiresLiveOpaqueProof(t *testing.T) {
	server := &Server{bridge: &localBridge{}}
	binding := registry.Binding{ID: "binding", MachineID: "machine", Generation: 1, IncarnationID: "incarnation", ExecutionEpoch: 7}
	peer := guestContext(binding)
	p := auth.Principal{ID: "owner", DeviceID: "device", CredentialID: "device-credential"}
	req := httptest.NewRequest("GET", "/v1/guest/local-bridge/devices", nil)
	req.Header.Set("X-Sandbox-Bridge-Source-Device-ID", p.DeviceID)
	if source, fence, err := server.resolveGuestBridgeSource(req, peer); err != nil || source != (bridgeSource{}) || fence != nil {
		t.Fatal("untrusted device ID acquired source authority")
	}

	req.Header.Set(bridgeSourceHeader, "stream.forged")
	if _, _, err := server.resolveGuestBridgeSource(req, peer); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("forged proof returned %v", err)
	}

	var revoked bool
	var env map[string]string
	_, end, err := server.issueLiveBridgeSource(bridgeExecStream, p, binding, &env, func(context.Context) error {
		if revoked {
			return auth.ErrUnauthenticated
		}
		return nil
	})
	proof := env[bridgeSourceEnv]
	if err != nil || proof == "" {
		t.Fatal("could not issue stream proof", err)
	}
	defer end()
	req.Header.Set(bridgeSourceHeader, proof)
	source, fence, err := server.resolveGuestBridgeSource(req, peer)
	if err != nil || source != (bridgeSource{DeviceID: p.DeviceID, CredentialID: p.CredentialID}) || fence == nil {
		t.Fatalf("live stream proof rejected: %v", err)
	}

	changed := peer
	changed.ExecutionEpoch++
	if _, _, err := server.resolveGuestBridgeSource(req, changed); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("prior execution proof returned %v", err)
	}
	req.Header.Add(bridgeSourceHeader, proof)
	if _, _, err := server.resolveGuestBridgeSource(req, peer); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("duplicate proof headers returned %v", err)
	}
	req.Header.Set(bridgeSourceHeader, proof)

	revoked = true
	if err := fence(t.Context()); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("revoked origin passed async fence: %v", err)
	}
	revoked = false
	end()
	if err := fence(t.Context()); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("closed stream passed async fence: %v", err)
	}
	if _, _, err := server.resolveGuestBridgeSource(req, peer); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("closed stream proof returned %v", err)
	}
}
