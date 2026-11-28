package managedoverlay

import (
	"context"
	"encoding/json"
	"errors"
	"math"

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

// TransferReady checks the exact route domain and both enrollment endpoints
// before M13 prepares a native target. Fixed internal stays local to M11.
func (c *Controller) TransferReady(ctx context.Context, t wc.NetworkTransfer) (bool, error) {
	d, err := c.transferDomain(t)
	if errors.Is(err, rt.ErrUnsupported) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	source, _ := d.member(t.SourceWorkerID)
	target, _ := d.member(t.TargetWorkerID)
	if _, err := d.status(ctx, source); err != nil {
		return false, err
	}
	if _, err := d.status(ctx, target); err != nil {
		return false, err
	}
	return true, nil
}

func (c *Controller) transferDomain(t wc.NetworkTransfer) (*domain, error) {
	d := c.domains[t.RouteDomainID]
	if d == nil || t.NetworkMode != rt.NativeNetwork {
		return nil, rt.ErrUnsupported
	}
	_, source := d.member(t.SourceWorkerID)
	_, target := d.member(t.TargetWorkerID)
	if !source || !target || t.SourceWorkerID == t.TargetWorkerID || !nodeproto.ValidID(t.MigrationID) ||
		!nodeproto.ValidID(t.MachineID) || !nodeproto.ValidID(t.AttachmentID) || !nodeproto.ValidID(t.TargetAttachmentID) ||
		t.ExpectedOwnerEpoch < 1 || t.ExpectedOwnerEpoch == math.MaxInt64 || t.TargetExecutionEpoch < 1 ||
		t.AttachmentRevision < 1 || t.TargetAttachmentRevision < 1 || t.PolicyRevision < 1 ||
		!t.PrivateAddress.Is4() || !d.CIDR.Contains(t.PrivateAddress) || t.PrivateAddress != t.GuestAddress {
		return nil, rt.ErrInvalid
	}
	return d, nil
}

// FenceTransferSource obtains the exact authenticated source route fence.
// M13 owns the independent writer fence and owner decision.
func (c *Controller) FenceTransferSource(ctx context.Context, in wc.OverlayFenceRequest) (wc.OverlaySourceFence, error) {
	d, err := c.transferDomain(in.Transfer)
	if err != nil {
		return wc.OverlaySourceFence{}, err
	}
	candidates, err := c.db.OverlayCandidates(ctx)
	if err != nil {
		return wc.OverlaySourceFence{}, err
	}
	t := in.Transfer
	for _, candidate := range candidates {
		if candidate.MachineID != t.MachineID || candidate.WorkerID != t.SourceWorkerID ||
			candidate.OwnerEpoch != t.ExpectedOwnerEpoch || candidate.PolicyRevision != t.PolicyRevision ||
			workerExecution(candidate) != in.Expected {
			continue
		}
		member, _ := d.member(t.SourceWorkerID)
		if member.Config.RuntimeInstanceID != candidate.RuntimeInstanceID {
			return wc.OverlaySourceFence{}, rt.ErrConflict
		}
		return member.Endpoint.FenceTransferSource(ctx, in)
	}
	return wc.OverlaySourceFence{}, registry.ErrStaleObservation
}

func withdrawalRecord(t wc.NetworkTransfer, source wc.OverlaySourceFence) (registry.OverlayWithdrawal, error) {
	if !source.Matches(t, source.Execution()) {
		return registry.OverlayWithdrawal{}, rt.ErrInvalid
	}
	transferJSON, err := json.Marshal(t)
	if err != nil {
		return registry.OverlayWithdrawal{}, err
	}
	sourceJSON, err := json.Marshal(source)
	if err != nil {
		return registry.OverlayWithdrawal{}, err
	}
	return registry.OverlayWithdrawal{
		MigrationID: t.MigrationID, RouteDomainID: t.RouteDomainID, MachineID: t.MachineID,
		PrivateIPv4: t.PrivateAddress.String(), TransferJSON: string(transferJSON), SourceJSON: string(sourceJSON), Phase: "withdrawn",
	}, nil
}

// WithdrawTransfer durably excludes the migrating route and waits for the
// exact snapshot receipt from every configured member before M13 can CAS.
func (c *Controller) WithdrawTransfer(ctx context.Context, t wc.NetworkTransfer, source wc.OverlaySourceFence) error {
	d, err := c.transferDomain(t)
	if err != nil {
		return err
	}
	record, err := withdrawalRecord(t, source)
	if err != nil {
		return err
	}
	if err := d.lock(ctx); err != nil {
		return err
	}
	defer d.unlock()
	if err := c.db.RecordOverlayWithdrawal(ctx, record, t.SourceWorkerID, t.ExpectedOwnerEpoch, source.SourceInstanceID, source.SourceIncarnationID, source.SourceExecutionEpoch); err != nil {
		return err
	}
	return c.publishRoutes(ctx, d, t.MigrationID, nil)
}

// PublishTransfer waits for fresh, exact target publication through all
// members. A response lost after M13's owner CAS can use CheckReady's receipt.
func (c *Controller) PublishTransfer(ctx context.Context, t wc.NetworkTransfer, receipt wc.NetworkTransferReceipt) error {
	d, err := c.transferDomain(t)
	if err != nil {
		return err
	}
	if !wc.VerifyNetworkTransferReceipt(receipt, t, wc.CommitTransfer) || !receipt.Published {
		return rt.ErrConflict
	}
	if err := d.lock(ctx); err != nil {
		return err
	}
	defer d.unlock()
	return c.publishRoutes(ctx, d, "", func(proofs []routeEvidence) error {
		for _, proof := range proofs {
			if provesTarget(proof, t) {
				return nil
			}
		}
		return registry.ErrStaleObservation
	})
}

// RestoreAbortedTransfer requires the exact target abortion and a verified,
// reopened attachment from the source Worker and unchanged machine owner.
// It accepts a replacement execution or lease with exactly verified geometry.
func (c *Controller) RestoreAbortedTransfer(ctx context.Context, t wc.NetworkTransfer, source wc.OverlaySourceFence, receipt wc.NetworkTransferReceipt, reopened wc.NetworkAttachment) error {
	d, err := c.transferDomain(t)
	if err != nil {
		return err
	}
	record, err := withdrawalRecord(t, source)
	if err != nil {
		return err
	}
	if !wc.VerifyNetworkTransferReceipt(receipt, t, wc.AbortTransfer) || receipt.Published ||
		reopened.Lease.Epoch < source.SourceExecutionEpoch ||
		reopened.Lease.Epoch == source.SourceExecutionEpoch && reopened.Lease.Attachment.ID == t.AttachmentID &&
			reopened.Lease.Revision <= t.AttachmentRevision {
		return rt.ErrConflict
	}
	if err := d.lock(ctx); err != nil {
		return err
	}
	defer d.unlock()
	proveSource := func(proof routeEvidence) bool {
		route := proof.route
		a := proof.attachment.Lease.Attachment
		return route.MachineID == t.MachineID && route.WorkerID == t.SourceWorkerID && route.OwnerEpoch == t.ExpectedOwnerEpoch &&
			proof.attachment == reopened && route.PolicyRevision == t.PolicyRevision && route.PrivateAddress == t.PrivateAddress &&
			a.GuestAddress == t.GuestAddress && a.Gateway == t.GuestGateway && a.Prefix == t.GuestPrefix && a.MAC == t.GuestMAC
	}
	member, _ := d.member(t.SourceWorkerID)
	evidence, err := c.eligibleEvidence(ctx, d, map[string]Member{t.SourceWorkerID: member})
	if err != nil {
		return err
	}
	for _, proof := range evidence {
		if !proveSource(proof) {
			continue
		}
		if err := c.db.FinishOverlayWithdrawal(ctx, record, "aborted", proof.candidate); err != nil {
			return err
		}
		return c.publishRoutes(ctx, d, "", func(proofs []routeEvidence) error {
			for _, current := range proofs {
				if proveSource(current) {
					return nil
				}
			}
			return registry.ErrStaleObservation
		})
	}
	return registry.ErrStaleObservation
}

func provesTarget(proof routeEvidence, t wc.NetworkTransfer) bool {
	route := proof.route
	a := proof.attachment.Lease.Attachment
	return route.MachineID == t.MachineID && route.WorkerID == t.TargetWorkerID && route.OwnerEpoch == t.ExpectedOwnerEpoch+1 &&
		route.Epoch == t.TargetExecutionEpoch && route.AttachmentID == t.TargetAttachmentID &&
		route.AttachmentRevision >= t.TargetAttachmentRevision && route.PolicyRevision == t.PolicyRevision &&
		route.PrivateAddress == t.PrivateAddress && a.GuestAddress == t.GuestAddress && a.Gateway == t.GuestGateway &&
		a.Prefix == t.GuestPrefix && a.MAC == t.GuestMAC
}

func (c *Controller) applyWithdrawals(ctx context.Context, d *domain, heldMigration string, proofs []routeEvidence) ([]routeEvidence, error) {
	withdrawals, err := c.db.OverlayWithdrawals(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	for _, record := range withdrawals {
		var t wc.NetworkTransfer
		var source wc.OverlaySourceFence
		if err := json.Unmarshal([]byte(record.TransferJSON), &t); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(record.SourceJSON), &source); err != nil {
			return nil, err
		}
		expected, err := withdrawalRecord(t, source)
		if err != nil || expected != record {
			return nil, rt.ErrConflict
		}
		target := false
		for _, proof := range proofs {
			if !provesTarget(proof, t) {
				continue
			}
			if t.MigrationID == heldMigration {
				return nil, rt.ErrConflict
			}
			if err := c.db.FinishOverlayWithdrawal(ctx, record, "transferred", proof.candidate); err != nil {
				return nil, err
			}
			target = true
			break
		}
		if !target {
			proofs = slicesWithoutWithdrawal(proofs, record)
		}
	}
	return proofs, nil
}

func slicesWithoutWithdrawal(proofs []routeEvidence, record registry.OverlayWithdrawal) []routeEvidence {
	remaining := proofs[:0]
	for _, proof := range proofs {
		if proof.route.MachineID != record.MachineID && proof.route.PrivateAddress.String() != record.PrivateIPv4 {
			remaining = append(remaining, proof)
		}
	}
	return remaining
}
