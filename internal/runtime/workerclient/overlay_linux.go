package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"

	rt "sandbox-platform/internal/runtime"
)

const (
	QueryOverlayStatus      = "QueryOverlayStatus"
	QueryOverlayProofStatus = "QueryOverlayProofStatus"
	ApplyOverlayRoutes      = "ApplyOverlayRoutes"

	// Leave room for the WorkerResource IPC envelope within its 64 KiB packet.
	MaxOverlaySnapshotBytes = 60 << 10
	OverlayLeaseSeconds     = 10
)

type OverlayStatusRequest struct {
	RouteDomainID string `json:"route_domain_id"`
}

type OverlayStatus struct {
	Configured            bool         `json:"configured"`
	WorkerID              string       `json:"worker_id"`
	RouteDomainID         string       `json:"route_domain_id"`
	NetworkID             string       `json:"network_id"`
	CIDR                  netip.Prefix `json:"cidr"`
	AllocationCIDR        netip.Prefix `json:"allocation_cidr"`
	PeerWorkerIDs         []string     `json:"peer_worker_ids"`
	Ready                 bool         `json:"ready"`
	Revision              int64        `json:"revision"`
	AcceptedRevision      int64        `json:"accepted_revision"`
	AttachmentStateDigest string       `json:"attachment_state_digest,omitempty"`
	IsolatedMembership    bool         `json:"isolated_membership,omitempty"`
	MachineDNSNames        bool         `json:"machine_dns_names,omitempty"`
}

type OverlayRoute struct {
	Execution
	MachineID          string     `json:"machine_id"`
	WorkerID           string     `json:"worker_id"`
	OwnerEpoch         int64      `json:"owner_epoch"`
	AttachmentID       string     `json:"attachment_id"`
	AttachmentRevision int64      `json:"attachment_revision"`
	PolicyRevision     int64      `json:"policy_revision"`
	Networks           []string   `json:"networks"`
	Isolated           bool       `json:"isolated,omitempty"`
	PrivateAddress     netip.Addr `json:"private_ipv4"`
	DNSName            string     `json:"dns_name"`
	MachineDNSName     string     `json:"machine_dns_name,omitempty"`
}

type OverlaySnapshot struct {
	RouteDomainID   string         `json:"route_domain_id"`
	Revision        int64          `json:"revision"`
	LeaseSeconds    int            `json:"lease_seconds"`
	ExpiresAtUnixMS int64          `json:"expires_at_unix_ms"`
	Routes          []OverlayRoute `json:"routes"`
}

type OverlayReceipt struct {
	RouteDomainID string `json:"route_domain_id"`
	Revision      int64  `json:"revision"`
}

func (s OverlaySnapshot) Matches(receipt OverlayReceipt) bool {
	return s.RouteDomainID == receipt.RouteDomainID && s.Revision == receipt.Revision
}

type OverlayControl interface {
	OverlayStatus(context.Context, OverlayStatusRequest) (OverlayStatus, error)
	ApplyOverlaySnapshot(context.Context, OverlaySnapshot) (OverlayReceipt, error)
}

func (c Client) OverlayStatus(ctx context.Context, in OverlayStatusRequest) (OverlayStatus, error) {
	return c.overlayStatus(ctx, in, QueryOverlayStatus)
}

// OverlayProofStatus includes an attachment evidence digest when supported.
// Older Workers return a standard status and the caller must reprobe every VM.
func (c Client) OverlayProofStatus(ctx context.Context, in OverlayStatusRequest) (OverlayStatus, error) {
	out, err := c.overlayStatus(ctx, in, QueryOverlayProofStatus)
	var fault *Fault
	if errors.As(err, &fault) && fault.Code == "E_CAPABILITY_UNSUPPORTED" {
		return c.OverlayStatus(ctx, in)
	}
	return out, err
}

func (c Client) overlayStatus(ctx context.Context, in OverlayStatusRequest, method string) (OverlayStatus, error) {
	var out OverlayStatus
	raw, _, err := c.call(ctx, request{Method: method, Payload: in}, nil, nil)
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(raw, &out); err != nil || out.RouteDomainID != in.RouteDomainID {
		return OverlayStatus{}, rt.ErrConflict
	}
	return out, nil
}

func (c Client) ApplyOverlaySnapshot(ctx context.Context, in OverlaySnapshot) (OverlayReceipt, error) {
	var out OverlayReceipt
	payload, err := json.Marshal(in)
	if err != nil || len(payload) > MaxOverlaySnapshotBytes {
		return out, rt.ErrInvalid
	}
	raw, _, err := c.call(ctx, request{Method: ApplyOverlayRoutes, Payload: json.RawMessage(payload)}, nil, nil)
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(raw, &out); err != nil || !in.Matches(out) {
		return OverlayReceipt{}, rt.ErrUncertain
	}
	return out, nil
}
