package customsmolvm

import (
	"context"
	"net/http"

	rt "sandbox-platform/internal/runtime"
)

var _ rt.StatePointControl = (*Adapter)(nil)

func statePointCapability(handshake Handshake, kind string) rt.Capability {
	name := rt.FullStateOperationCapability(kind)
	capability := handshake.Capabilities[name]
	if capability.Status == "unsupported" || capability.Status == "unavailable" ||
		(capability.Status == "supported" && capability.Supported && capability.ContractVersion == 1 && capability.VerifiedProfile == "managed-block-v1") {
		return capability
	}
	return rt.FullStateCapabilities(false)[name]
}

func (a *Adapter) StatePointCapability(ctx context.Context, kind string) (rt.Capability, error) {
	capabilities := make(map[string]rt.Capability, 1)
	err := a.StatePointCapabilities(ctx, capabilities, kind)
	return capabilities[rt.FullStateOperationCapability(kind)], err
}

func (a *Adapter) StatePointCapabilities(ctx context.Context, dst map[string]rt.Capability, kinds ...string) error {
	endpoint, handshake, err := a.connect(ctx)
	if err != nil {
		return err
	}
	endpoint.CloseIdleConnections()
	for _, kind := range kinds {
		dst[rt.FullStateOperationCapability(kind)] = statePointCapability(handshake, kind)
	}
	return nil
}

func (a *Adapter) SubmitStatePoint(ctx context.Context, request rt.StatePointSubmission) (rt.OperationReceipt, error) {
	if !rt.ManagedStatePoint(request.Kind) || !identifier.MatchString(request.OperationID) ||
		!validDigest(request.RequestDigest) || !identifier.MatchString(request.Parameters.CaptureID) ||
		!identifier.MatchString(request.Expected.InstanceID) || request.Expected.ExecutionEpoch < 0 ||
		(request.Kind == rt.VMRestore) != (request.Expected.IncarnationID == nil) {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	return a.postOperation(ctx, extensionPath+"/operations", request, request.OperationID, func(_ *http.Client, h Handshake) error {
		if capability := statePointCapability(h, request.Kind); !capability.Supported {
			return &rt.CapabilityError{Capability: rt.FullStateOperationCapability(request.Kind), Status: capability}
		}
		return nil
	}, nil, true)
}
