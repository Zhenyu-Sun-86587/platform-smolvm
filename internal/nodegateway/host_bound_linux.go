package nodegateway

import (
	"context"
	"net/http"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (s *Server) registerHostBoundWorkerRPC(mux *http.ServeMux) {
	register := func(method string, staged bool) {
		workerExecutionRPC(s, mux, method, func(in wc.HostBoundDeliveryRequest) wc.Execution { return in.Expected },
			func(ctx context.Context, _ nodeproto.Route, route Route, in wc.HostBoundDeliveryRequest) (wc.HostBoundDeliveryReceipt, error) {
				defer func() {
					for i := range in.Bindings {
						clear(in.Bindings[i].Value)
					}
				}()
				if staged != (in.Phase != "") {
					return wc.HostBoundDeliveryReceipt{}, rt.ErrInvalid
				}
				return route.Worker.ApplyHostBoundDelivery(ctx, in)
			})
	}
	register("host-bound-delivery", false)
	register("host-bound-delivery-staged", true)
}
