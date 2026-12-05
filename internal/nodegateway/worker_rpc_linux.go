package nodegateway

import (
	"context"
	"errors"
	"net/http"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (s *Server) registerExtraWorkerRPC(mux *http.ServeMux) {
	workerExecutionRPC(s, mux, "bucket-status", wc.BucketExecution,
		func(ctx context.Context, _ nodeproto.Route, route Route, in rt.ExecutionRef) (rt.BucketStorageStatus, error) {
			return route.Worker.BucketStatus(ctx, in)
		})
	workerExecutionRPC(s, mux, "bucket-configure",
		func(in rt.BucketStorageRequest) wc.Execution { return wc.BucketExecution(in.Expected) },
		func(ctx context.Context, _ nodeproto.Route, route Route, in rt.BucketStorageRequest) (rt.BucketStorageStatus, error) {
			if err := s.state.allows(false, true); err != nil {
				return rt.BucketStorageStatus{}, err
			}
			return route.Worker.BucketConfigure(ctx, in)
		})
	serverRPC(s, mux, nodeproto.WorkerPath+"disk-backup", s.control, 120*time.Second, true,
		func(ctx context.Context, scope nodeproto.Route, route Route, in rt.DiskBackupRequest) (nodeproto.WorkerResult[rt.DiskBackupReceipt], error) {
			var empty rt.DiskBackupReceipt
			if !nodeproto.ValidID(in.AttemptID) || !nodeproto.ValidID(in.BackupID) || in.OwnerEpoch < 1 || in.BindingGeneration < 1 {
				return workerResult(empty, rt.ErrInvalid)
			}
			if route.Worker.Socket == "" {
				return workerResult(empty, rt.ErrUnsupported)
			}
			if !nodeproto.OwnsManagedInstance(scope.LocalInstanceID, in.Expected.InstanceID) {
				return workerResult(empty, &nodeproto.Failure{Code: nodeproto.CodeRoute})
			}
			if in.SourceBundle != "" && (in.Action != rt.DiskBackupDelete || !nodeproto.ValidDigest(in.SourceBundle)) {
				return workerResult(empty, rt.ErrInvalid)
			}
			if in.Action != rt.DiskBackupDelete {
				expected := wc.Execution{InstanceID: in.Expected.InstanceID, IncarnationID: in.Expected.IncarnationID, Epoch: in.Expected.ExecutionEpoch}
				if err := requireWorkerExecution(ctx, scope, route, expected); err != nil {
					return workerResult(empty, err)
				}
			}
			return workerResult(route.Worker.DiskBackup(ctx, in))
		})
	for _, hostBound := range []struct {
		method string
		staged bool
	}{{"host-bound-delivery", false}, {"host-bound-delivery-staged", true}} {
		workerExecutionRPC(s, mux, hostBound.method, func(in wc.HostBoundDeliveryRequest) wc.Execution { return in.Expected },
			func(ctx context.Context, _ nodeproto.Route, route Route, in wc.HostBoundDeliveryRequest) (wc.HostBoundDeliveryReceipt, error) {
				defer func() {
					for i := range in.Bindings {
						clear(in.Bindings[i].Value)
					}
				}()
				if hostBound.staged != (in.Phase != "") {
					return wc.HostBoundDeliveryReceipt{}, rt.ErrInvalid
				}
				return route.Worker.ApplyHostBoundDelivery(ctx, in)
			})
	}
	workerExecutionRPC(s, mux, "network-memberships", func(in wc.NetworkMembershipRequest) wc.Execution { return in.Expected },
		func(ctx context.Context, _ nodeproto.Route, route Route, in wc.NetworkMembershipRequest) (wc.NetworkMembership, error) {
			return route.Worker.ApplyMachineNetworkMembership(ctx, in)
		})
	workerExecutionRPC(s, mux, "egress-allowlist/get", func(in wc.Execution) wc.Execution { return in },
		func(ctx context.Context, _ nodeproto.Route, route Route, in wc.Execution) (wc.EgressPolicy, error) {
			return route.Worker.GetEgressAllowlist(ctx, in)
		})
	workerExecutionRPC(s, mux, "egress-allowlist/apply", func(in wc.ApplyEgressRequest) wc.Execution { return in.Expected },
		func(ctx context.Context, _ nodeproto.Route, route Route, in wc.ApplyEgressRequest) (wc.EgressPolicy, error) {
			if err := s.state.allows(false, true); err != nil {
				return wc.EgressPolicy{}, err
			}
			return route.Worker.ApplyEgressAllowlist(ctx, in)
		})
	workerExecutionRPC(s, mux, "private-machine-dns", func(in wc.PrivateDNSRequest) wc.Execution { return in.Expected },
		func(ctx context.Context, _ nodeproto.Route, route Route, in wc.PrivateDNSRequest) (wc.PrivateDNSReceipt, error) {
			return route.Worker.SetPrivateMachineDNS(ctx, in)
		})
	workerExecutionRPC(s, mux, "network-transfer-reserve", func(in wc.TransferReservation) wc.Execution { return in.Expected },
		func(ctx context.Context, _ nodeproto.Route, route Route, in wc.TransferReservation) (wc.TransferReservationReceipt, error) {
			if in.TargetWorkerID != s.authority.WorkerID || !nodeproto.ValidID(in.OperationID) ||
				!nodeproto.ValidDigest(in.RequestDigest) || !nodeproto.ValidID(in.NetworkID) ||
				!nodeproto.ValidID(in.MigrationID) || !in.PrivateAddress.Is4() || !in.GuestAddress.Is4() {
				return wc.TransferReservationReceipt{}, rt.ErrInvalid
			}
			return route.Worker.ReserveTransferTarget(ctx, in)
		})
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

func (s *Server) registerOperationWait(mux *http.ServeMux) {
	slots := make(chan struct{}, 32)
	serverRPC(s, mux, nodeproto.WaitOperationPath, slots, 2*time.Second, true,
		func(ctx context.Context, scope nodeproto.Route, route Route, in rt.OperationChange) (nodeproto.OperationChanged, error) {
			if !nodeproto.ValidID(in.OperationID) || !nodeproto.ValidID(in.InstanceID) ||
				(in.MigrationCursor == "" && in.Revision < 1) ||
				(in.MigrationCursor != "" && (in.Revision != 0 || in.Fork != nil || !nodeproto.ValidDigest(in.MigrationCursor))) ||
				(in.Fork != nil && (in.Fork.SettledChildren < 0 || in.Fork.SettledChildren > 32)) ||
				(in.Access != nil && (!nodeproto.ValidID(in.Access.Principal) || len(in.Access.WakeStage) > 32 || in.Fork != nil || in.MigrationCursor != "")) {
				return nodeproto.OperationChanged{}, rt.ErrInvalid
			}
			if !nodeproto.OwnsManagedInstance(scope.LocalInstanceID, in.InstanceID) {
				return nodeproto.OperationChanged{}, &nodeproto.Failure{Code: nodeproto.CodeRoute}
			}
			if route.Worker.Socket == "" {
				return nodeproto.OperationChanged{}, rt.ErrUnsupported
			}
			changed, err := route.Worker.WaitOperationChange(ctx, in)
			return nodeproto.OperationChanged{Changed: changed}, err
		})
}

func (s *Server) registerSavedFiles(mux *http.ServeMux) {
	backupRPC(s, mux, make(chan struct{}, 2), nodeproto.SavedFilesPath, func(ctx context.Context, scope nodeproto.Route, route Route, in rt.SavedFileRequest) (backupSource, error) {
		if route.Worker.Socket == "" {
			return backupSource{}, rt.ErrUnsupported
		}
		if !nodeproto.OwnsManagedInstance(scope.LocalInstanceID, in.InstanceID) {
			return backupSource{}, &nodeproto.Failure{Code: nodeproto.CodeRoute}
		}
		worker := route.Worker
		if in.SourceBundle != "" {
			if !nodeproto.ValidDigest(in.SourceBundle) {
				return backupSource{}, rt.ErrInvalid
			}
			worker.Bundle, scope.BundleDigest = in.SourceBundle, in.SourceBundle
		}
		selection := []wc.BackupCapture{{CaptureID: in.CaptureID, OperationID: in.SourceOperationID, ManifestDigest: in.ManifestDigest}}
		if err := verifyBackupCaptures(ctx, scope, selection, worker.QueryOperation); err != nil {
			return backupSource{}, err
		}
		file, size, err := worker.OpenSavedFiles(ctx, in)
		return backupSource{file: file, size: size}, savedFileRPCError(err)
	})
}

func savedFileRPCError(err error) error {
	var fault *rt.Error
	if errors.As(err, &fault) && nodeproto.SavedFileFault(fault.Code) {
		return &nodeproto.Failure{Code: fault.Code}
	}
	return err
}
