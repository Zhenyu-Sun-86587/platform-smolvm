package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

type migrationNetwork struct {
	Source         wc.NetworkAttachment        `json:"source_attachment"`
	Membership     wc.NetworkMembership        `json:"membership"`
	Ready          *migrationNetworkReadyProof `json:"ready,omitempty"`
	Prepared       *wc.NetworkTransferReceipt  `json:"prepared,omitempty"`
	FenceRequested bool                        `json:"fence_requested,omitempty"`
	OverlayFence   *wc.OverlaySourceFence      `json:"overlay_fence,omitempty"`
	Withdrawn      bool                        `json:"withdrawn,omitempty"`
	TargetAbort    *wc.NetworkTransferReceipt  `json:"target_abort,omitempty"`
	Committed      *wc.NetworkTransferReceipt  `json:"committed,omitempty"`
}

type migrationNetworkReadyProof struct {
	Transfer      wc.NetworkTransfer `json:"transfer"`
	OperationID   string             `json:"operation_id"`
	RequestDigest string             `json:"request_digest"`
}

func (d *migrationDriver) seedMigrationNetwork(ctx context.Context, source wc.NetworkAttachment) error {
	// Network capability must cover reversal of the exact source TAP after a
	// pre-decision fence, as well as a target that stays closed until M11
	// receives the committed owner decision. The transfer RPCs alone do not
	// establish either property.
	var supported struct {
		ReversibleNetwork bool `json:"reversible_network"`
	}
	inspect := d.record.Evidence.Receipts[rt.MigrationInspectSource]
	if len(inspect.Details) != 0 {
		if err := json.Unmarshal(inspect.Details, &supported); err != nil {
			return err
		}
	}
	mode := source.Lease.Attachment.Mode
	if !supported.ReversibleNetwork || mode == rt.NativeNetwork && d.engine.ManagedOverlay == nil ||
		mode != rt.FixedInternalNetwork && mode != rt.NativeNetwork {
		return &rt.Error{Code: "NOT_SUPPORTED", Message: "attached network requires a held target and reversible source TAP for the same transfer"}
	}
	policy, err := d.engine.DB.MachineNetworkPolicy(ctx, d.record.Ticket.MachineID)
	if err != nil {
		return err
	}
	if policy.Status != "applied" || policy.PolicyRevision < 1 || source.PolicyRevision != policy.PolicyRevision &&
		!(source.PolicyRevision == 0 && policy.PolicyRevision == 1) {
		return fmt.Errorf("%w: source network membership has no matching applied receipt", registry.ErrConflict)
	}
	if wc.TransferForAdapter(d.target, d.record.Ticket.Target.BundleDigest) == nil {
		return rt.ErrUnsupported
	}
	d.record.Evidence.Network = JSON(migrationNetwork{Source: source,
		Membership: wc.NetworkMembership{PolicyRevision: policy.PolicyRevision, Networks: policy.Networks}})
	return nil
}

func (d *migrationDriver) loadNetwork() (migrationNetwork, error) {
	var n migrationNetwork
	err := json.Unmarshal(d.record.Evidence.Network, &n)
	return n, err
}

func (d *migrationDriver) saveNetwork(n migrationNetwork) {
	d.record.Evidence.Network = JSON(n)
}

func (d *migrationDriver) loadReadyNetwork(n *migrationNetwork) error {
	if n.Ready != nil {
		return nil
	}
	var proof struct {
		Network *migrationNetworkReadyProof `json:"network"`
	}
	ready := d.record.Evidence.Receipts[rt.MigrationPrepareTarget]
	if err := json.Unmarshal(ready.Details, &proof); err != nil || proof.Network == nil {
		return rt.ErrUncertain
	}
	net := proof.Network
	ticket := d.record.Ticket
	t := net.Transfer
	if t.ValidateSource(n.Source) != nil || t.MigrationID != ticket.ID || t.MachineID != ticket.MachineID ||
		t.SourceWorkerID != ticket.Source.WorkerID || t.TargetWorkerID != ticket.Target.WorkerID ||
		t.ExpectedOwnerEpoch != ticket.Source.OwnerEpoch || t.TargetExecutionEpoch != ticket.Target.Execution.ExecutionEpoch ||
		t.PolicyRevision != n.Membership.PolicyRevision || t.TargetAttachmentID == "" || t.TargetAttachmentRevision < 1 ||
		net.OperationID == "" || net.RequestDigest == "" {
		return rt.ErrUncertain
	}
	n.Ready = net
	return nil
}

func (d *migrationDriver) networkCall(ctx context.Context, n migrationNetwork, method string) (wc.NetworkTransferReceipt, error) {
	control := wc.TransferForAdapter(d.target, d.record.Ticket.Target.BundleDigest)
	if control == nil || n.Ready == nil {
		return wc.NetworkTransferReceipt{}, rt.ErrUnsupported
	}
	t := n.Ready.Transfer
	call := wc.NetworkTransferRequest{Expected: WorkerExecution(migrationBinding(d.record.Ticket.Target)),
		OperationID: n.Ready.OperationID, RequestDigest: n.Ready.RequestDigest,
		Payload: wc.NetworkTransferPayload{Transfer: t}}
	if method == wc.PrepareTransfer {
		call.Payload.Membership = &n.Membership
	}
	if method == wc.CommitTransfer {
		decision := d.record.OwnerDecision()
		if decision == nil {
			return wc.NetworkTransferReceipt{}, registry.ErrOperationState
		}
		call.Payload.OwnerDecision = &wc.NetworkOwnerDecision{MigrationID: decision.MigrationID,
			PreviousOwnerEpoch: decision.Source.OwnerEpoch, OwnerEpoch: decision.Target.OwnerEpoch, OwnerWorkerID: decision.Target.WorkerID}
		call.Payload.SourceFence = n.OverlayFence
	}
	receipt, err := control.TransferNetworkAttachment(ctx, method, call)
	if err != nil {
		return wc.NetworkTransferReceipt{}, err
	}
	if !wc.VerifyNetworkTransferReceipt(receipt, t, method) {
		return wc.NetworkTransferReceipt{}, rt.ErrUncertain
	}
	return receipt, nil
}

func (d *migrationDriver) advanceNetwork(ctx context.Context) error {
	n, err := d.loadNetwork()
	if err != nil {
		return d.fail(ctx, err)
	}
	switch d.record.Phase {
	case migrationNetworkReady:
		if err := d.loadReadyNetwork(&n); err != nil {
			return d.fail(ctx, err)
		}
		transfer := n.Ready.Transfer
		if transfer.NetworkMode == rt.NativeNetwork {
			allowed, err := d.engine.ManagedOverlay.TransferReady(ctx, transfer)
			if err != nil {
				return d.fail(ctx, err)
			}
			if !allowed {
				return d.fail(ctx, rt.ErrUnsupported)
			}
		}
		if _, err := d.networkCall(ctx, n, wc.PrepareTransfer); err != nil {
			return d.fail(ctx, err)
		}
		receipt, err := d.networkCall(ctx, n, wc.CheckReady)
		if err != nil {
			return d.fail(ctx, err)
		}
		if receipt.State != "prepared" || receipt.Published {
			return d.fail(ctx, rt.ErrUncertain)
		}
		n.Prepared = &receipt
		next := rt.MigrationFenceSource
		if transfer.NetworkMode == rt.NativeNetwork {
			n.FenceRequested = true
			next = migrationNetworkFence
		}
		d.saveNetwork(n)
		return d.save(ctx, next)
	case migrationNetworkFence:
		if err := d.takeOverlayFence(ctx, &n); err != nil {
			return d.fail(ctx, err)
		}
		d.saveNetwork(n)
		return d.save(ctx, rt.MigrationFenceSource)
	case migrationNetworkDrain:
		if n.OverlayFence != nil {
			if err := d.engine.ManagedOverlay.WithdrawTransfer(ctx, n.Ready.Transfer, *n.OverlayFence); err != nil {
				return d.fail(ctx, err)
			}
			n.Withdrawn = true
		}
		d.saveNetwork(n)
		return d.save(ctx, registry.MigrationSourceFenced)
	case migrationNetworkPublish:
		if n.Committed == nil {
			receipt, err := d.networkCall(ctx, n, wc.CommitTransfer)
			if err != nil {
				return d.fail(ctx, err)
			}
			if !receipt.Published {
				return d.fail(ctx, rt.ErrUncertain)
			}
			n.Committed = &receipt
			d.saveNetwork(n)
			return d.save(ctx, registry.MigrationActivating)
		}
		target := migrationBinding(d.record.Ticket.Target)
		target.MachineID = d.record.Ticket.MachineID
		if n.Membership.PolicyRevision > 1 {
			if err := d.engine.DB.RecordMachineNetworkPolicy(ctx, target, n.Membership.PolicyRevision); err != nil {
				return d.fail(ctx, err)
			}
		}
		if n.Ready.Transfer.NetworkMode == rt.NativeNetwork {
			if err := d.engine.ManagedOverlay.PublishTransfer(ctx, n.Ready.Transfer, *n.Committed); err != nil {
				return d.fail(ctx, err)
			}
		}
		return d.save(ctx, migrationGuestRebind)
	default:
		return registry.ErrOperationState
	}
}

func (d *migrationDriver) takeOverlayFence(ctx context.Context, n *migrationNetwork) error {
	if n.Ready == nil || d.engine.ManagedOverlay == nil {
		return rt.ErrUnsupported
	}
	expected := WorkerExecution(migrationBinding(d.record.Ticket.Source))
	receipt, err := d.engine.ManagedOverlay.FenceTransferSource(ctx, wc.OverlayFenceRequest{Transfer: n.Ready.Transfer, Expected: expected})
	if err != nil {
		return err
	}
	if !receipt.Matches(n.Ready.Transfer, expected) {
		return rt.ErrUncertain
	}
	n.OverlayFence = &receipt
	return nil
}

func (d *migrationDriver) abortNetworkTarget(ctx context.Context) (bool, error) {
	n, err := d.loadNetwork()
	if err != nil {
		return false, err
	}
	if migrationPrior(d.record, rt.MigrationPrepareTarget) != nil && n.TargetAbort == nil {
		priorReady := n.Ready != nil
		if err := d.loadReadyNetwork(&n); err != nil {
			return false, err
		}
		if !priorReady {
			// PrepareTransfer may have been dispatched before a lost reply.
			// Replay that closed-gate intent to establish the same journal.
			if _, err := d.networkCall(ctx, n, wc.PrepareTransfer); err != nil {
				return false, err
			}
		}
		receipt, err := d.networkCall(ctx, n, wc.AbortTransfer)
		if err != nil {
			return false, err
		}
		n.TargetAbort = &receipt
		d.saveNetwork(n)
		return true, d.save(ctx, registry.MigrationAborting)
	}
	if n.FenceRequested && !n.Withdrawn {
		if n.OverlayFence == nil {
			if err := d.takeOverlayFence(ctx, &n); err != nil {
				return false, err
			}
		}
		if err := d.engine.ManagedOverlay.WithdrawTransfer(ctx, n.Ready.Transfer, *n.OverlayFence); err != nil {
			return false, err
		}
		n.Withdrawn = true
		d.saveNetwork(n)
		return true, d.save(ctx, registry.MigrationAborting)
	}
	return false, nil
}

func (d *migrationDriver) restoreAbortedNetwork(ctx context.Context) error {
	n, err := d.loadNetwork()
	if err != nil || !n.Withdrawn {
		return err
	}
	resume := d.record.Evidence.Receipts[rt.MigrationResumeSource]
	var receipt struct {
		Reopened *wc.NetworkAttachment `json:"reopened_attachment"`
	}
	if err := json.Unmarshal(resume.Details, &receipt); err != nil || receipt.Reopened == nil || n.TargetAbort == nil || n.OverlayFence == nil {
		return rt.ErrUncertain
	}
	return d.engine.ManagedOverlay.RestoreAbortedTransfer(ctx, n.Ready.Transfer, *n.OverlayFence, *n.TargetAbort, *receipt.Reopened)
}
