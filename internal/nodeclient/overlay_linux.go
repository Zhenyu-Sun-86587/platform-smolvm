package nodeclient

import (
	"context"

	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (a *Adapter) OverlayStatus(ctx context.Context, in wc.OverlayStatusRequest) (wc.OverlayStatus, error) {
	out, err := workerCall[wc.OverlayStatusRequest, wc.OverlayStatus](ctx, a, "overlay/status", in)
	if err == nil && out.RouteDomainID != in.RouteDomainID {
		return wc.OverlayStatus{}, rt.ErrConflict
	}
	return out, err
}

func (a *Adapter) ApplyOverlaySnapshot(ctx context.Context, in wc.OverlaySnapshot) (wc.OverlayReceipt, error) {
	out, err := workerCall[wc.OverlaySnapshot, wc.OverlayReceipt](ctx, a, "overlay/routes", in)
	if err == nil && !in.Matches(out) {
		return wc.OverlayReceipt{}, transportError(true)
	}
	return out, err
}

func (a *Adapter) FenceTransferSource(ctx context.Context, in wc.OverlayFenceRequest) (wc.OverlaySourceFence, error) {
	out, err := workerCall[wc.OverlayFenceRequest, wc.OverlaySourceFence](ctx, a, "overlay/fence-transfer", in)
	if err == nil && !out.Matches(in.Transfer, in.Expected) {
		return wc.OverlaySourceFence{}, transportError(true)
	}
	return out, err
}
