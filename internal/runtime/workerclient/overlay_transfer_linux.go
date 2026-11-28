package workerclient

import (
	"context"
	"encoding/json"
	"net/netip"

	rt "sandbox-platform/internal/runtime"
)

const FenceOverlayTransfer = "FenceOverlayTransfer"

type OverlayFenceRequest struct {
	Expected Execution       `json:"expected"`
	Transfer NetworkTransfer `json:"transfer"`
}

type OverlaySourceFence struct {
	Transfer                 NetworkTransfer `json:"transfer"`
	MigrationID              string          `json:"migration_id"`
	MachineID                string          `json:"machine_id"`
	SourceWorkerID           string          `json:"source_worker_id"`
	ExpectedOwnerEpoch       int64           `json:"expected_owner_epoch"`
	SourceInstanceID         string          `json:"source_instance_id"`
	SourceIncarnationID      string          `json:"source_incarnation_id"`
	SourceExecutionEpoch     int64           `json:"source_execution_epoch"`
	SourceAttachmentID       string          `json:"source_attachment_id"`
	SourceAttachmentRevision int64           `json:"source_attachment_revision"`
	RouteDomainID            string          `json:"route_domain_id"`
	PrivateAddress           netip.Addr      `json:"private_ipv4"`
}

func (f OverlaySourceFence) Execution() Execution {
	return Execution{InstanceID: f.SourceInstanceID, IncarnationID: f.SourceIncarnationID, Epoch: f.SourceExecutionEpoch}
}

func (f OverlaySourceFence) Matches(t NetworkTransfer, execution Execution) bool {
	return f.Transfer == t && f.MigrationID == t.MigrationID && f.MachineID == t.MachineID && f.SourceWorkerID == t.SourceWorkerID &&
		f.ExpectedOwnerEpoch == t.ExpectedOwnerEpoch && f.SourceExecutionEpoch > 0 && f.SourceInstanceID != "" &&
		f.SourceIncarnationID != "" && f.Execution() == execution &&
		f.SourceAttachmentID == t.AttachmentID && f.SourceAttachmentRevision == t.AttachmentRevision &&
		f.RouteDomainID == t.RouteDomainID && f.PrivateAddress == t.PrivateAddress
}

type OverlayFenceControl interface {
	FenceTransferSource(context.Context, OverlayFenceRequest) (OverlaySourceFence, error)
}

func (c Client) FenceTransferSource(ctx context.Context, in OverlayFenceRequest) (OverlaySourceFence, error) {
	var out OverlaySourceFence
	payload := struct {
		Transfer NetworkTransfer `json:"transfer"`
	}{in.Transfer}
	raw, _, err := c.call(ctx, request{Method: FenceOverlayTransfer, Expected: &in.Expected, Payload: payload}, nil, nil)
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(raw, &out); err != nil || !out.Matches(in.Transfer, in.Expected) {
		return OverlaySourceFence{}, rt.ErrUncertain
	}
	return out, nil
}
