package nodegateway

import (
	"context"
	"net/http"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (s *Server) registerNetworkTransferWorkerRPC(mux *http.ServeMux) {
	for _, method := range []string{wc.PrepareTransfer, wc.CheckReady, wc.CommitTransfer, wc.AbortTransfer} {
		workerExecutionRPC(s, mux, "network-transfer/"+method, func(in wc.NetworkTransferRequest) wc.Execution { return in.Expected },
			func(ctx context.Context, _ nodeproto.Route, route Route, in wc.NetworkTransferRequest) (wc.NetworkTransferReceipt, error) {
				if in.Payload.Transfer.TargetWorkerID != s.authority.WorkerID || !nodeproto.ValidID(in.OperationID) ||
					!nodeproto.ValidDigest(in.RequestDigest) {
					return wc.NetworkTransferReceipt{}, rt.ErrInvalid
				}
				return route.Worker.TransferNetworkAttachment(ctx, method, in)
			})
	}
}
