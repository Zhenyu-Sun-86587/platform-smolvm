package nodegateway

import (
	"context"
	"net/http"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (s *Server) registerDiskBackupWorkerRPC(mux *http.ServeMux) {
	serverRPC(s, mux, nodeproto.WorkerPath+"disk-backup", s.control, 120*time.Second, true,
		func(ctx context.Context, scope nodeproto.Route, route Route, in rt.DiskBackupRequest) (nodeproto.WorkerResult[rt.DiskBackupReceipt], error) {
			empty := rt.DiskBackupReceipt{}
			if !nodeproto.ValidID(in.AttemptID) || !nodeproto.ValidID(in.BackupID) || in.OwnerEpoch < 1 || in.BindingGeneration < 1 {
				return workerResult(empty, rt.ErrInvalid)
			}
			if route.Worker.Socket == "" {
				return workerResult(empty, rt.ErrUnsupported)
			}
			if !nodeproto.OwnsManagedInstance(scope.LocalInstanceID, in.Expected.InstanceID) {
				return workerResult(empty, &nodeproto.Failure{Code: nodeproto.CodeRoute})
			}
			if in.Action != rt.DiskBackupDelete {
				expected := wc.Execution{InstanceID: in.Expected.InstanceID, IncarnationID: in.Expected.IncarnationID, Epoch: in.Expected.ExecutionEpoch}
				if err := requireWorkerExecution(ctx, scope, route, expected); err != nil {
					return workerResult(empty, err)
				}
			}
			return workerResult(route.Worker.DiskBackup(ctx, in))
		})
}
