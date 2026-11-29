package nodeclient

import (
	"context"

	"sandbox-platform/internal/hostbound"

	wc "sandbox-platform/internal/runtime/workerclient"
)

func (a *Adapter) ApplyHostBoundDelivery(ctx context.Context, in wc.HostBoundDeliveryRequest) (wc.HostBoundDeliveryReceipt, error) {
	if len(in.Bindings) > 0 {
		if err := hostbound.Validate(in.Bindings); err != nil {
			return wc.HostBoundDeliveryReceipt{}, &wc.Fault{Code: "E_HOST_BOUND_UNAVAILABLE", Message: err.Error()}
		}
	}
	method := "host-bound-delivery"
	if in.Phase != "" {
		method = "host-bound-delivery-staged"
	}
	receipt, err := workerCall[wc.HostBoundDeliveryRequest, wc.HostBoundDeliveryReceipt](ctx, a, method, in)
	if err == nil && !wc.VerifyHostBoundReceipt(in, receipt) {
		return wc.HostBoundDeliveryReceipt{}, transportError(true)
	}
	return receipt, err
}
