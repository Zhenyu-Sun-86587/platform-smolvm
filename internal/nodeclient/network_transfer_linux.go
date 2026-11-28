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

func (a *Adapter) ReserveTransferTarget(ctx context.Context, in wc.TransferReservation) (wc.TransferReservationReceipt, error) {
	receipt, err := workerCall[wc.TransferReservation, wc.TransferReservationReceipt](ctx, a, "network-transfer-reserve", in)
	if err == nil && !wc.VerifyTransferReservation(in, receipt) {
		return wc.TransferReservationReceipt{}, transportError(true)
	}
	return receipt, err
}
