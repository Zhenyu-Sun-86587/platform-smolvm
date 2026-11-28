package nodegateway

import (
	"context"
	"net/http"

	"sandbox-platform/internal/nodeproto"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (s *Server) registerMachineNetworkWorkerRPC(mux *http.ServeMux) {
	workerExecutionRPC(s, mux, "network-memberships", func(in wc.NetworkMembershipRequest) wc.Execution { return in.Expected },
		func(ctx context.Context, _ nodeproto.Route, route Route, in wc.NetworkMembershipRequest) (wc.NetworkMembership, error) {
			return route.Worker.ApplyMachineNetworkMembership(ctx, in)
		})
}
