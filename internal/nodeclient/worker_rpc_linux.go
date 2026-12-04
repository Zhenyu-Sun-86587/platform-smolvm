package nodeclient

import (
	"context"
	"errors"
	"io"

	"sandbox-platform/internal/hostbound"
	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

var (
	_ rt.BucketStorage   = (*Adapter)(nil)
	_ rt.SavedFileReader = (*Adapter)(nil)
)

func (a *Adapter) BucketStatus(ctx context.Context, in rt.ExecutionRef) (rt.BucketStorageStatus, error) {
	out, err := workerCall[rt.ExecutionRef, rt.BucketStorageStatus](ctx, a, "bucket-status", in)
	return out, wc.BucketFault(err)
}

func (a *Adapter) BucketConfigure(ctx context.Context, in rt.BucketStorageRequest) (rt.BucketStorageStatus, error) {
	out, err := workerCall[rt.BucketStorageRequest, rt.BucketStorageStatus](ctx, a, "bucket-configure", in)
	return out, wc.BucketFault(err)
}

func (a *Adapter) DiskBackup(ctx context.Context, in rt.DiskBackupRequest) (rt.DiskBackupReceipt, error) {
	return workerCall[rt.DiskBackupRequest, rt.DiskBackupReceipt](ctx, a, "disk-backup", in)
}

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

func (a *Adapter) ApplyMachineNetworkMembership(ctx context.Context, in wc.NetworkMembershipRequest) (wc.NetworkMembership, error) {
	return workerCall[wc.NetworkMembershipRequest, wc.NetworkMembership](ctx, a, "network-memberships", in)
}

func (a *Adapter) GetEgressAllowlist(ctx context.Context, expected wc.Execution) (wc.EgressPolicy, error) {
	return workerCall[wc.Execution, wc.EgressPolicy](ctx, a, "egress-allowlist/get", expected)
}

func (a *Adapter) ApplyEgressAllowlist(ctx context.Context, in wc.ApplyEgressRequest) (wc.EgressPolicy, error) {
	out, err := workerCall[wc.ApplyEgressRequest, wc.EgressPolicy](ctx, a, "egress-allowlist/apply", in)
	if err == nil && !out.Equal(in.Policy) {
		return wc.EgressPolicy{}, rt.ErrUncertain
	}
	return out, err
}

func (a *Adapter) SetPrivateMachineDNS(ctx context.Context, in wc.PrivateDNSRequest) (wc.PrivateDNSReceipt, error) {
	return workerCall[wc.PrivateDNSRequest, wc.PrivateDNSReceipt](ctx, a, "private-machine-dns", in)
}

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

func (a *Adapter) ReadSavedFiles(ctx context.Context, in rt.SavedFileRequest, out io.Writer) (rt.SavedFileResult, error) {
	r, size, _, err := backupStream(ctx, a, nodeproto.SavedFilesPath, in)
	if err != nil {
		var fault *nodeproto.Failure
		if errors.As(err, &fault) && nodeproto.SavedFileFault(fault.Code) {
			msg := map[string]string{
				"FILE_NOT_FOUND": "The path does not exist in the saved filesystem.",
				"FILE_TYPE":      "The saved path has an unsupported file type.",
				"FILE_TOO_LARGE": "The saved read exceeds its limit.",
				"FILE_RANGE":     "The requested range falls outside the saved file.",
				"RESOURCE_LIMIT": "The Worker has reached its saved file reader or scratch space limit.",
			}[fault.Code]
			if msg == "" {
				msg = "This path is unavailable in the saved filesystem."
			}
			return rt.SavedFileResult{}, &rt.Error{Code: fault.Code, Message: msg}
		}
		return rt.SavedFileResult{}, err
	}
	defer r.Close()
	return rt.ReadSavedFileFrame(ctx, r, size, in, out)
}
