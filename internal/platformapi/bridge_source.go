package platformapi

import (
	"context"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

const bridgeSourceHeader = "X-Sandbox-Bridge-Source-Proof"
const bridgeSourceEnv = "SANDBOX_GUEST_BRIDGE_SOURCE_PROOF"

type bridgeStreamKind string

const (
	bridgeExecStream bridgeStreamKind = "stream"
	bridgeSSHStream  bridgeStreamKind = "ssh"
)

func principalBridgeSource(p auth.Principal) bridgeSource {
	if p.DeviceID == "" {
		return bridgeSource{}
	}
	return bridgeSource{DeviceID: p.DeviceID, CredentialID: p.CredentialID}
}

func bridgeSourceBinding(source bridgeSource) string {
	if source.DeviceID == "" {
		return "unbound"
	}
	return "bound"
}

type liveBridgeSource struct {
	source bridgeSource
	peer   auth.AttestedGuestContext
	check  func(context.Context) error
}

// The Guest receives an opaque delegation, never the platform credential. The
// delegation is usable only against the same attested Guest execution while
// the originating stream and principal are still current.
func (s *Server) issueLiveBridgeSource(kind bridgeStreamKind, p auth.Principal, b registry.Binding, env *map[string]string, check func(context.Context) error) (bridgeSource, func(), error) {
	source := principalBridgeSource(p)
	if s.bridge == nil || source.DeviceID == "" {
		return bridgeSource{}, func() {}, nil
	}
	proof, err := registry.NewID(string(kind) + ".")
	if err != nil {
		return bridgeSource{}, nil, err
	}
	s.bridge.sourceProofs.Store(proof, liveBridgeSource{source: source, peer: guestContext(b), check: check})
	if *env == nil {
		*env = make(map[string]string, 1)
	}
	(*env)[bridgeSourceEnv] = proof
	return source, func() { s.bridge.sourceProofs.Delete(proof) }, nil
}

func addBridgeSourceResponse(headers http.Header, source bridgeSource) {
	headers.Set("X-Sandbox-Bridge-Source-Binding", bridgeSourceBinding(source))
	if source.DeviceID != "" {
		headers.Set("X-Sandbox-Bridge-Source-Device-ID", source.DeviceID)
	}
}

func (s *Server) currentBridgeExecution(ctx context.Context, peer auth.AttestedGuestContext) (registry.Binding, error) {
	machine, err := s.DB.GetMachine(ctx, peer.MachineID)
	if err != nil {
		return registry.Binding{}, err
	}
	binding := machine.CurrentBinding
	if machine.DeletedAt != nil || binding == nil || binding.Status != "current" ||
		machine.BindingGeneration != peer.Generation || binding.PowerState != registry.PowerRunning || guestContext(*binding) != peer {
		return registry.Binding{}, auth.ErrUnauthenticated
	}
	return *binding, nil
}

func automationBridgeSource(device, capturedCredential, originalActorCredential string) bridgeSource {
	if device == "" {
		return bridgeSource{}
	}
	if capturedCredential == "" {
		// Legacy persisted Jobs only stored the original device and their
		// then-current actor credential. Bridge selection checks the pair
		// against the approved device and fails closed if they do not match.
		capturedCredential = originalActorCredential
	}
	return bridgeSource{DeviceID: device, CredentialID: capturedCredential}
}
