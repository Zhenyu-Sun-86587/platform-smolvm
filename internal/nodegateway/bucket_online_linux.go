package nodegateway

import (
	"context"
	"net/http"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (s *Server) registerBucketWorkerRPC(mux *http.ServeMux) {
	workerExecutionRPC(s, mux, "bucket-status", wc.BucketExecution,
		func(ctx context.Context, _ nodeproto.Route, route Route, in rt.ExecutionRef) (rt.BucketStorageStatus, error) {
			return route.Worker.BucketStatus(ctx, in)
		})
	workerExecutionRPC(s, mux, "bucket-configure",
		func(in rt.BucketStorageRequest) wc.Execution { return wc.BucketExecution(in.Expected) },
		func(ctx context.Context, _ nodeproto.Route, route Route, in rt.BucketStorageRequest) (rt.BucketStorageStatus, error) {
			if err := gateAllows(ctx, s.journal.db, false, true); err != nil {
				return rt.BucketStorageStatus{}, err
			}
			return route.Worker.BucketConfigure(ctx, in)
		})
}
