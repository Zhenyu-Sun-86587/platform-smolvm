package nodeclient

import (
	"context"

	wc "sandbox-platform/internal/runtime/workerclient"
)

func (a *Adapter) ApplyMachineNetworkMembership(ctx context.Context, in wc.NetworkMembershipRequest) (wc.NetworkMembership, error) {
	return workerCall[wc.NetworkMembershipRequest, wc.NetworkMembership](ctx, a, "network-memberships", in)
}
