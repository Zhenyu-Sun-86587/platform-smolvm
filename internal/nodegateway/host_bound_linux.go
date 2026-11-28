package nodegateway

import (
	"context"
	"net/http"

	"sandbox-platform/internal/nodeproto"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (s *Server) registerHostBoundWorkerRPC(mux *http.ServeMux) {
	workerExecutionRPC(s, mux, "host-bound-delivery", func(in wc.HostBoundDeliveryRequest) wc.Execution { return in.Expected },
		func(ctx context.Context, _ nodeproto.Route, route Route, in wc.HostBoundDeliveryRequest) (wc.HostBoundDeliveryReceipt, error) {
			defer func() {
				for i := range in.Bindings {
					clear(in.Bindings[i].Value)
				}
			}()
			return route.Worker.ApplyHostBoundDelivery(ctx, in)
		})
}
