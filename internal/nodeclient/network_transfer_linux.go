package nodeclient

import (
	"context"

	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (a *Adapter) TransferNetworkAttachment(ctx context.Context, method string, in wc.NetworkTransferRequest) (wc.NetworkTransferReceipt, error) {
	if !wc.NetworkTransferMethod(method) {
		return wc.NetworkTransferReceipt{}, rt.ErrInvalid
	}
	result, err := workerCall[wc.NetworkTransferRequest, wc.NetworkTransferReceipt](ctx, a, "network-transfer/"+method, in)
	if err == nil && !wc.VerifyNetworkTransferReceipt(result, in.Payload.Transfer, method) {
		return wc.NetworkTransferReceipt{}, transportError(method != wc.CheckReady)
	}
	return result, err
}
