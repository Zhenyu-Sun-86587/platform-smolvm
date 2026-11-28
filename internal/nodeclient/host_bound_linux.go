package nodeclient

import (
	"context"

	wc "sandbox-platform/internal/runtime/workerclient"
)

func (a *Adapter) ApplyHostBoundDelivery(ctx context.Context, in wc.HostBoundDeliveryRequest) (wc.HostBoundDeliveryReceipt, error) {
	receipt, err := workerCall[wc.HostBoundDeliveryRequest, wc.HostBoundDeliveryReceipt](ctx, a, "host-bound-delivery", in)
	if err == nil && !wc.VerifyHostBoundReceipt(in, receipt) {
		return wc.HostBoundDeliveryReceipt{}, transportError(true)
	}
	return receipt, err
}
