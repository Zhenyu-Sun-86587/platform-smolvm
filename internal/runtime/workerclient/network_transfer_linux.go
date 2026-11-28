package workerclient

import (
	"context"
	"encoding/json"
	"net/netip"

	rt "sandbox-platform/internal/runtime"
)

type NetworkTransfer struct {
	MachineID                string     `json:"machine_id"`
	SourceWorkerID           string     `json:"source_worker_id"`
	TargetWorkerID           string     `json:"target_worker_id"`
	ExpectedOwnerEpoch       int64      `json:"expected_owner_epoch"`
	TargetExecutionEpoch     int64      `json:"target_execution_epoch"`
	AttachmentID             string     `json:"attachment_id"`
	AttachmentRevision       int64      `json:"attachment_revision"`
	TargetAttachmentID       string     `json:"target_attachment_id"`
	TargetAttachmentRevision int64      `json:"target_attachment_revision"`
	PolicyRevision           int64      `json:"policy_revision"`
	MigrationID              string     `json:"migration_id"`
	NetworkMode              string     `json:"network_mode"`
	PrivateAddress           netip.Addr `json:"private_ipv4"`
	GuestAddress             netip.Addr `json:"guest_ipv4"`
	GuestGateway             netip.Addr `json:"guest_gateway_ipv4"`
	GuestPrefix              uint8      `json:"guest_prefix"`
	GuestMAC                 [6]uint8   `json:"guest_mac"`
	RouteDomainID            string     `json:"route_domain_id"`
}

// ValidateSource is called while the source is still published. M13 fences it
// and commits the new platform owner before sending the Worker decision.
func (t NetworkTransfer) ValidateSource(a NetworkAttachment) error {
	lease := a.Lease
	d := lease.Attachment
	revision := a.PolicyRevision
	if revision == 0 {
		revision = 1 // Pre-membership Worker receipts only represent the default pool.
	}
	if lease.State != "attached" || lease.Gate != "open" || lease.Revision != t.AttachmentRevision ||
		revision != t.PolicyRevision || d.ID != t.AttachmentID || d.RouteDomain != t.RouteDomainID ||
		d.Mode != t.NetworkMode || d.Address != t.PrivateAddress || d.GuestAddress != t.GuestAddress ||
		d.Gateway != t.GuestGateway || d.Prefix != t.GuestPrefix || d.MAC != t.GuestMAC {
		return rt.ErrConflict
	}
	return nil
}

// NetworkOwnerDecision is created from M13's committed owner transition.
type NetworkOwnerDecision struct {
	MigrationID        string `json:"migration_id"`
	PreviousOwnerEpoch int64  `json:"previous_owner_epoch"`
	OwnerEpoch         int64  `json:"owner_epoch"`
	OwnerWorkerID      string `json:"owner_worker_id"`
}

type NetworkTransferPayload struct {
	Transfer      NetworkTransfer       `json:"transfer"`
	Membership    *NetworkMembership    `json:"membership,omitempty"`
	OwnerDecision *NetworkOwnerDecision `json:"owner_decision,omitempty"`
}

type NetworkTransferRequest struct {
	Expected      Execution              `json:"expected"`
	OperationID   string                 `json:"operation_id"`
	RequestDigest string                 `json:"request_digest"`
	Payload       NetworkTransferPayload `json:"payload"`
}

type NetworkTransferReceipt struct {
	Transfer           NetworkTransfer `json:"transfer"`
	State              string          `json:"state"`
	ActivationRevision int64           `json:"activation_revision"`
	Published          bool            `json:"published"`
}

const (
	PrepareTransfer = "PrepareTransfer"
	CheckReady      = "CheckReady"
	CommitTransfer  = "CommitTransfer"
	AbortTransfer   = "AbortTransfer"
)

func NetworkTransferMethod(method string) bool {
	switch method {
	case PrepareTransfer, CheckReady, CommitTransfer, AbortTransfer:
		return true
	default:
		return false
	}
}

type TransferControl interface {
	TransferNetworkAttachment(context.Context, string, NetworkTransferRequest) (NetworkTransferReceipt, error)
}

func TransferForAdapter(adapter rt.Adapter, bundle string) TransferControl {
	if remote, ok := adapter.(TransferControl); ok {
		return remote
	}
	if local, ok := adapter.(interface{ WorkerSocket() string }); ok && local.WorkerSocket() != "" && bundle != "" {
		return Client{Socket: local.WorkerSocket(), Bundle: bundle}
	}
	return nil
}

func VerifyNetworkTransferReceipt(receipt NetworkTransferReceipt, transfer NetworkTransfer, method string) bool {
	if receipt.Transfer != transfer || receipt.ActivationRevision < 1 || (receipt.Published && receipt.State != "committed") {
		return false
	}
	switch method {
	case PrepareTransfer:
		return receipt.State == "prepared"
	case CheckReady:
		return receipt.State == "prepared" || receipt.State == "committed" || receipt.State == "aborted"
	case CommitTransfer:
		return receipt.State == "committed"
	case AbortTransfer:
		return receipt.State == "aborted"
	default:
		return false
	}
}

func (c Client) TransferNetworkAttachment(ctx context.Context, method string, change NetworkTransferRequest) (NetworkTransferReceipt, error) {
	var receipt NetworkTransferReceipt
	if !NetworkTransferMethod(method) {
		return receipt, rt.ErrInvalid
	}
	raw, _, err := c.call(ctx, request{
		Method: method, Expected: &change.Expected, OperationID: change.OperationID,
		RequestDigest: change.RequestDigest, Payload: change.Payload,
	}, nil, nil)
	if err != nil {
		return receipt, err
	}
	if err := json.Unmarshal(raw, &receipt); err != nil ||
		!VerifyNetworkTransferReceipt(receipt, change.Payload.Transfer, method) {
		return NetworkTransferReceipt{}, rt.ErrUncertain
	}
	return receipt, nil
}
