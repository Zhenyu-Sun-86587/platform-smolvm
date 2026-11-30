package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

type historicalMigrationAttachment struct {
	PublishedRevision int64 `json:"published_revision"`
	RetiredRevision   int64 `json:"retired_revision"`
}

type migrationNetwork struct {
	Source       wc.NetworkAttachment           `json:"source_attachment"`
	Membership   wc.NetworkMembership           `json:"membership"`
	Historical   *historicalMigrationAttachment `json:"historical_network,omitempty"`
	Ready        *migrationNetworkReadyProof    `json:"ready,omitempty"`
	Prepared     *wc.NetworkTransferReceipt     `json:"prepared,omitempty"`
	OverlayFence *wc.OverlaySourceFence         `json:"overlay_fence,omitempty"`
	Withdrawn    bool                           `json:"withdrawn,omitempty"`
	TargetAbort  *wc.NetworkTransferReceipt     `json:"target_abort,omitempty"`
	Committed    *wc.NetworkTransferReceipt     `json:"committed,omitempty"`
}

type migrationNetworkReadyProof struct {
	Transfer      wc.NetworkTransfer `json:"transfer"`
	OperationID   string             `json:"operation_id"`
	RequestDigest string             `json:"request_digest"`
}

func (d *migrationDriver) inspectNetwork(ctx context.Context) error {
	m := d.record
	var details struct {
		Supported  bool                           `json:"reversible_network"`
		Source     *wc.NetworkAttachment          `json:"source_attachment"`
		Historical *historicalMigrationAttachment `json:"historical_network"`
	}
	if receipt := m.Evidence.Receipts[rt.MigrationInspectSource]; len(receipt.Details) != 0 {
		if err := json.Unmarshal(receipt.Details, &details); err != nil {
			return rt.ErrUncertain
		}
	}
	machine, err := d.engine.DB.GetMachine(ctx, m.Ticket.MachineID)
	if err != nil {
		return err
	}
	var spec struct {
		Network *rt.LaunchNetwork `json:"network"`
	}
	if err := json.Unmarshal(machine.Spec, &spec); err != nil {
		return err
	}
	if m.Evidence.SourcePower == registry.PowerRunning {
		a, err := d.lookupMigrationAttachment(ctx, workerExecutionRef(m.Ticket.Source.Execution))
		var fault *wc.Fault
		if err == nil {
			a.PolicyRevision = defaultMigrationPolicyRevision(a.PolicyRevision)
			if details.Source != nil {
				details.Source.PolicyRevision = defaultMigrationPolicyRevision(details.Source.PolicyRevision)
			}
			if details.Source != nil && *details.Source != a || details.Historical != nil {
				return rt.ErrUncertain
			}
			details.Source = &a
		} else if !errors.Is(err, rt.ErrNotFound) && !(errors.As(err, &fault) && fault.Code == "E_NOT_FOUND") {
			return err
		} else if details.Source != nil || details.Historical != nil {
			return rt.ErrUncertain
		}
	}
	if details.Source == nil {
		if spec.Network != nil || details.Historical != nil {
			return &rt.Error{Code: "NOT_SUPPORTED", Message: "configured private attachment requires the exact published source lease", Cause: rt.ErrUnsupported}
		}
		d.record.Evidence.Connection = "isolated"
		return nil
	}

	source := *details.Source
	source.PolicyRevision = defaultMigrationPolicyRevision(source.PolicyRevision)
	expected := workerExecutionRef(m.Ticket.Source.Execution)
	if m.Evidence.SourcePower != registry.PowerRunning {
		history := details.Historical
		expected.IncarnationID = m.Ticket.Source.BindingIncarnationID
		if history == nil || history.PublishedRevision < 1 || history.PublishedRevision > source.Lease.Revision ||
			source.Lease.Revision == math.MaxInt64 || history.RetiredRevision != source.Lease.Revision+1 {
			return &rt.Error{Code: "NOT_SUPPORTED", Message: "inactive source lacks an exact historically published and retired lease", Cause: rt.ErrUnsupported}
		}
	}
	if !validMigrationAttachment(source, expected, m.Ticket.Source.BundleDigest) {
		return rt.ErrUncertain
	}
	attachment := source.Lease.Attachment
	if spec.Network != nil && (spec.Network.NetworkID != source.NetworkID ||
		spec.Network.Mode != "" && spec.Network.Mode != attachment.Mode ||
		spec.Network.RouteDomainID != "" && spec.Network.RouteDomainID != attachment.RouteDomain) {
		return fmt.Errorf("%w: source network differs from the machine network selection", registry.ErrConflict)
	}
	if !details.Supported || attachment.Mode != rt.FixedInternalNetwork && attachment.Mode != rt.NativeNetwork {
		return &rt.Error{Code: "NOT_SUPPORTED", Message: "attached network requires a held target and a reversible source TAP", Cause: rt.ErrUnsupported}
	}
	if attachment.Mode == rt.NativeNetwork {
		if d.engine.ManagedOverlay == nil {
			return migrationRouteDomainUnavailable()
		}
		ready, err := d.engine.ManagedOverlay.TransferDomainReady(ctx, attachment.RouteDomain, source.NetworkID, m.Ticket.Source.WorkerID, m.Ticket.Target.WorkerID)
		if err != nil {
			return err
		}
		if !ready {
			return migrationRouteDomainUnavailable()
		}
	}
	policy, err := d.engine.DB.MachineNetworkPolicy(ctx, m.Ticket.MachineID)
	if err != nil {
		return err
	}
	if policy.Status != "applied" || policy.PolicyRevision < 1 || source.PolicyRevision != policy.PolicyRevision {
		return fmt.Errorf("%w: source network membership has no matching applied receipt", registry.ErrConflict)
	}
	d.saveNetwork(migrationNetwork{Source: source, Historical: details.Historical,
		Membership: wc.NetworkMembership{PolicyRevision: policy.PolicyRevision, Networks: policy.Networks}})
	return nil
}

func defaultMigrationPolicyRevision(revision int64) int64 {
	if revision == 0 {
		return 1
	}
	return revision
}

func migrationRouteDomainUnavailable() error {
	return &rt.Error{Code: "MIGRATION_ROUTE_DOMAIN_UNAVAILABLE",
		Message: "source and target require an enabled shared route domain for the published network", Cause: rt.ErrUnsupported}
}

func workerExecutionRef(ref rt.ExecutionRef) wc.Execution {
	return wc.Execution{InstanceID: ref.InstanceID, IncarnationID: ref.IncarnationID, Epoch: ref.ExecutionEpoch}
}

func validMigrationAttachment(a wc.NetworkAttachment, expected wc.Execution, bundle string) bool {
	lease := a.Lease
	net := lease.Attachment
	return lease.Execution == expected && expected.IncarnationID != "" && expected.Epoch > 0 && lease.Bundle == bundle &&
		lease.RouteID == "deep" && nodeproto.ValidID(lease.HostBootID) && lease.State == "attached" && lease.Gate == "open" && lease.Revision > 0 &&
		nodeproto.ValidID(lease.LeaseID) && nodeproto.ValidID(lease.OperationID) && nodeproto.ValidID(lease.Session) &&
		nodeproto.ValidDigest(a.RequestDigest) && nodeproto.ValidID(a.NetworkID) && a.DNSName != "" &&
		net.Schema == "NetworkAttachment/1" && nodeproto.ValidID(net.ID) && nodeproto.ValidID(net.RouteDomain) && net.DeviceID == "net0" &&
		net.Address.Is4() && net.Address.IsPrivate() && net.GuestAddress.Is4() && net.Gateway.Is4() &&
		net.Prefix > 0 && net.Prefix <= 32 && net.MAC != [6]uint8{}
}

func (d *migrationDriver) lookupMigrationAttachment(ctx context.Context, expected wc.Execution) (wc.NetworkAttachment, error) {
	if reader, ok := d.source.(migrationAttachmentReader); ok {
		return reader.LookupAttachment(ctx, expected)
	}
	if local, ok := d.source.(interface{ WorkerSocket() string }); ok && local.WorkerSocket() != "" {
		client := wc.Client{Socket: local.WorkerSocket(), Bundle: d.record.Ticket.Source.BundleDigest}
		return client.LookupAttachment(ctx, expected)
	}
	return wc.NetworkAttachment{}, &rt.Error{Code: "NOT_SUPPORTED", Message: "source route cannot attest to its network attachment", Cause: rt.ErrUnsupported}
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
	var proof struct {
		Network  *migrationNetworkReadyProof `json:"network"`
		Prepared *wc.NetworkTransferReceipt  `json:"network_prepared"`
	}
	ready := d.record.Evidence.Receipts[rt.MigrationPrepareTarget]
	if err := json.Unmarshal(ready.Details, &proof); err != nil || proof.Network == nil || proof.Prepared == nil {
		return rt.ErrUncertain
	}
	net := proof.Network
	ticket := d.record.Ticket
	t := net.Transfer
	if t.ValidateSource(n.Source) != nil || t.MigrationID != ticket.ID || t.MachineID != ticket.MachineID ||
		t.SourceWorkerID != ticket.Source.WorkerID || t.TargetWorkerID != ticket.Target.WorkerID ||
		t.ExpectedOwnerEpoch != ticket.Source.OwnerEpoch || t.TargetExecutionEpoch != ticket.Target.Execution.ExecutionEpoch ||
		t.PolicyRevision != n.Membership.PolicyRevision || !nodeproto.ValidID(t.TargetAttachmentID) || t.TargetAttachmentRevision < 1 ||
		net.OperationID != ticket.TargetOperationID() || net.RequestDigest != ticket.Digest() ||
		!wc.VerifyNetworkTransferReceipt(*proof.Prepared, t, wc.PrepareTransfer) || proof.Prepared.Published {
		return rt.ErrUncertain
	}
	n.Ready, n.Prepared = net, proof.Prepared
	return nil
}

func (d *migrationDriver) acceptSourceNetworkFence(n *migrationNetwork) error {
	var details struct {
		Overlay *wc.OverlaySourceFence `json:"overlay_fence"`
		Writer  string                 `json:"writer_gate"`
		Relay   string                 `json:"relay_gate"`
		TAP     string                 `json:"tap_gate"`
	}
	fence := d.record.Evidence.Receipts[rt.MigrationFenceSource]
	hold := d.record.Evidence.Receipts[rt.MigrationHoldSource]
	if n.Ready == nil || hold.ManifestDigest != fence.ManifestDigest || hold.CaptureID != fence.CaptureID ||
		json.Unmarshal(fence.Details, &details) != nil {
		return rt.ErrUncertain
	}
	if n.Historical == nil {
		if details.Writer != "capture_stop_reserved" || details.Relay != "parked" || details.TAP != "closed" {
			return rt.ErrUncertain
		}
	} else if details.Writer != "confirmed_stopped" || details.Relay != "exited" || details.TAP != "retired" {
		return rt.ErrUncertain
	}
	if n.Ready.Transfer.NetworkMode == rt.NativeNetwork {
		if details.Overlay == nil || !details.Overlay.Matches(n.Ready.Transfer, n.Source.Lease.Execution) {
			return rt.ErrUncertain
		}
	} else if details.Overlay != nil {
		return rt.ErrUncertain
	}
	n.OverlayFence = details.Overlay
	return nil
}

func (d *migrationDriver) withdrawMigrationNetwork(ctx context.Context, n *migrationNetwork) error {
	if n.OverlayFence == nil {
		return nil
	}
	if d.engine.ManagedOverlay == nil {
		return migrationRouteDomainUnavailable()
	}
	if err := d.engine.ManagedOverlay.WithdrawTransfer(ctx, n.Ready.Transfer, *n.OverlayFence); err != nil {
		return err
	}
	n.Withdrawn = true
	return nil
}

func (d *migrationDriver) recordMigrationNetworkActivation() error {
	n, err := d.loadNetwork()
	if err != nil || n.Ready == nil || n.Prepared == nil {
		return rt.ErrUncertain
	}
	var details struct {
		Published *wc.NetworkTransferReceipt `json:"network_published"`
	}
	activation := d.record.Evidence.Receipts[rt.MigrationActivateTarget]
	if json.Unmarshal(activation.Details, &details) != nil || details.Published == nil ||
		!wc.VerifyNetworkTransferReceipt(*details.Published, n.Ready.Transfer, wc.CommitTransfer) ||
		!details.Published.Published || details.Published.ActivationRevision < n.Prepared.ActivationRevision {
		return rt.ErrUncertain
	}
	n.Committed = details.Published
	d.saveNetwork(n)
	return nil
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
		if n.Ready.Transfer.NetworkMode == rt.NativeNetwork {
			if d.engine.ManagedOverlay == nil {
				return d.fail(ctx, migrationRouteDomainUnavailable())
			}
			ready, err := d.engine.ManagedOverlay.TransferReady(ctx, n.Ready.Transfer)
			if err != nil {
				return d.fail(ctx, err)
			}
			if !ready {
				return d.fail(ctx, migrationRouteDomainUnavailable())
			}
		}
		d.saveNetwork(n)
		return d.save(ctx, rt.MigrationFenceSource)
	case migrationNetworkDrain:
		if err := d.withdrawMigrationNetwork(ctx, &n); err != nil {
			return d.fail(ctx, err)
		}
		d.saveNetwork(n)
		return d.save(ctx, registry.MigrationSourceFenced)
	case migrationNetworkPublish:
		if n.Ready == nil || n.Committed == nil {
			return d.fail(ctx, rt.ErrUncertain)
		}
		target := migrationBinding(d.record.Ticket.Target)
		target.MachineID = d.record.Ticket.MachineID
		if n.Membership.PolicyRevision > 1 {
			if err := d.engine.DB.RecordMachineNetworkPolicy(ctx, target, n.Membership.PolicyRevision); err != nil {
				return d.fail(ctx, err)
			}
		}
		if n.Ready.Transfer.NetworkMode == rt.NativeNetwork {
			if d.engine.ManagedOverlay == nil {
				return d.fail(ctx, migrationRouteDomainUnavailable())
			}
			if err := d.engine.ManagedOverlay.PublishTransfer(ctx, n.Ready.Transfer, *n.Committed); err != nil {
				return d.fail(ctx, err)
			}
		}
		d.record.Evidence.Milestones.NetworkReady = time.Now().UnixMilli()
		return d.save(ctx, migrationGuestRebind)
	default:
		return registry.ErrOperationState
	}
}

func (d *migrationDriver) acceptNetworkTargetAbort() error {
	n, err := d.loadNetwork()
	if err != nil {
		return err
	}
	var details struct {
		Aborted *wc.NetworkTransferReceipt `json:"network_aborted"`
		Writer  bool                       `json:"writer_closed"`
		TAP     bool                       `json:"tap_closed"`
		Relay   bool                       `json:"relay_closed"`
	}
	abort := d.record.Evidence.Receipts[rt.MigrationAbortTarget]
	if json.Unmarshal(abort.Details, &details) != nil || !details.Writer || !details.TAP || !details.Relay {
		return rt.ErrUncertain
	}
	if n.Ready == nil && migrationPrior(d.record, rt.MigrationPrepareTarget) != nil {
		if err := d.loadReadyNetwork(&n); err != nil {
			return err
		}
	}
	if n.Ready != nil {
		if details.Aborted == nil || !wc.VerifyNetworkTransferReceipt(*details.Aborted, n.Ready.Transfer, wc.AbortTransfer) ||
			details.Aborted.Published || n.Prepared == nil || details.Aborted.ActivationRevision < n.Prepared.ActivationRevision {
			return rt.ErrUncertain
		}
		n.TargetAbort = details.Aborted
	}
	d.saveNetwork(n)
	return nil
}

// A restarted broker can adopt the same TAP while its forwarding is closed.
// The recovery receipt accounts for those lease revisions before reopening.
type migrationRecoveredTAP struct {
	OriginalRevision int64  `json:"original_revision"`
	ClosedRevision   int64  `json:"closed_revision"`
	BrokerSessionID  string `json:"broker_session_id"`
}

func (p migrationRecoveredTAP) matches(original, reopened wc.NetworkLease) bool {
	return p.OriginalRevision == original.Revision && p.ClosedRevision > original.Revision &&
		reopened.Revision > p.ClosedRevision && reopened.Revision-p.ClosedRevision == 1 &&
		nodeproto.ValidID(p.BrokerSessionID) && p.BrokerSessionID != original.Session
}

func (d *migrationDriver) restoreAbortedNetwork(ctx context.Context) error {
	n, err := d.loadNetwork()
	if err != nil {
		return err
	}
	resume := d.record.Evidence.Receipts[rt.MigrationResumeSource]
	var details struct {
		Reopened  *wc.NetworkAttachment  `json:"reopened_attachment"`
		Recovered *migrationRecoveredTAP `json:"recovered_tap"`
	}
	request := rt.MigrationStepRequest{Ticket: d.record.Ticket, Step: rt.MigrationResumeSource}
	if !request.Matches(resume) || json.Unmarshal(resume.Details, &details) != nil {
		return rt.ErrUncertain
	}
	if n.Historical != nil {
		if details.Reopened != nil || details.Recovered != nil {
			return rt.ErrUncertain
		}
		if n.Withdrawn {
			if n.OverlayFence == nil || n.Ready == nil || n.TargetAbort == nil || d.engine.ManagedOverlay == nil {
				return rt.ErrUncertain
			}
			return d.engine.ManagedOverlay.RestoreInactiveTransfer(ctx, d.record.Ticket, n.Ready.Transfer, *n.OverlayFence, *n.TargetAbort)
		}
		return nil
	}
	if details.Reopened == nil || !validMigrationAttachment(*details.Reopened, n.Source.Lease.Execution, n.Source.Lease.Bundle) {
		return rt.ErrUncertain
	}
	reopened := *details.Reopened
	reopened.PolicyRevision = defaultMigrationPolicyRevision(reopened.PolicyRevision)
	original := n.Source.Lease
	if reopened.Lease.Attachment != original.Attachment || reopened.NetworkID != n.Source.NetworkID ||
		reopened.DNSName != n.Source.DNSName || reopened.PolicyRevision != n.Source.PolicyRevision ||
		reopened.RequestDigest != n.Source.RequestDigest || reopened.Lease.OperationID != original.OperationID ||
		reopened.Lease.LeaseID != original.LeaseID || reopened.Lease.Session != original.Session || reopened.Lease.HostBootID != original.HostBootID {
		return rt.ErrUncertain
	}
	if proof := details.Recovered; proof != nil {
		if n.Ready == nil || n.TargetAbort == nil || !proof.matches(original, reopened.Lease) {
			return rt.ErrUncertain
		}
	} else if reopened.Lease.Revision < original.Revision || reopened.Lease.Revision-original.Revision > 1 ||
		n.OverlayFence != nil && reopened.Lease.Revision == original.Revision {
		return rt.ErrUncertain
	}
	observed, err := d.lookupMigrationAttachment(ctx, reopened.Lease.Execution)
	if err != nil {
		return err
	}
	observed.PolicyRevision = defaultMigrationPolicyRevision(observed.PolicyRevision)
	if observed != reopened {
		return rt.ErrUncertain
	}
	if original.Attachment.Mode == rt.FixedInternalNetwork {
		return nil
	}
	if d.engine.ManagedOverlay == nil {
		return migrationRouteDomainUnavailable()
	}
	if n.Withdrawn {
		if n.Ready == nil || n.OverlayFence == nil || n.TargetAbort == nil {
			return rt.ErrUncertain
		}
		return d.engine.ManagedOverlay.RestoreAbortedTransfer(ctx, n.Ready.Transfer, *n.OverlayFence, *n.TargetAbort, reopened)
	}
	return d.engine.ManagedOverlay.ConfirmAbortedSource(ctx, d.record.Ticket, reopened)
}
