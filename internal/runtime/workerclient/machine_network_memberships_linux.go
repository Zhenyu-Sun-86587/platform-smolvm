package workerclient

import (
	"context"
	"encoding/json"
	"slices"

	rt "sandbox-platform/internal/runtime"
)

type NetworkMembership struct {
	PolicyRevision int64    `json:"policy_revision"`
	Networks       []string `json:"networks"`
}

type NetworkMembershipRequest struct {
	Expected   Execution         `json:"expected"`
	Membership NetworkMembership `json:"membership"`
}

type MembershipControl interface {
	ApplyMachineNetworkMembership(context.Context, NetworkMembershipRequest) (NetworkMembership, error)
}

func MembershipForAdapter(adapter rt.Adapter, bundle string) MembershipControl {
	if remote, ok := adapter.(MembershipControl); ok {
		return remote
	}
	if local, ok := adapter.(interface{ WorkerSocket() string }); ok && local.WorkerSocket() != "" && bundle != "" {
		return Client{Socket: local.WorkerSocket(), Bundle: bundle}
	}
	return nil
}

func (c Client) ApplyMachineNetworkMembership(ctx context.Context, change NetworkMembershipRequest) (NetworkMembership, error) {
	var receipt NetworkMembership
	raw, _, err := c.call(ctx, request{
		Method:   "ApplyMachineNetworkMembership",
		Expected: &change.Expected,
		Payload:  change.Membership,
	}, nil, nil)
	if err != nil {
		return receipt, err
	}
	if err := json.Unmarshal(raw, &receipt); err != nil ||
		receipt.PolicyRevision != change.Membership.PolicyRevision || receipt.Networks == nil ||
		!slices.Equal(receipt.Networks, change.Membership.Networks) {
		return NetworkMembership{}, rt.ErrUncertain
	}
	return receipt, nil
}
