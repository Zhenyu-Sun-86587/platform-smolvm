package nodegateway

import (
	"context"
	"errors"
	"net/http"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

func (s *Server) registerSavedFiles(mux *http.ServeMux) {
	backupRPC(s, mux, make(chan struct{}, 2), nodeproto.SavedFilesPath, func(ctx context.Context, scope nodeproto.Route, route Route, in rt.SavedFileRequest) (backupSource, error) {
		if route.Worker.Socket == "" {
			return backupSource{}, rt.ErrUnsupported
		}
		if !nodeproto.OwnsManagedInstance(scope.LocalInstanceID, in.InstanceID) {
			return backupSource{}, &nodeproto.Failure{Code: nodeproto.CodeRoute}
		}
		selection := []wc.BackupCapture{{CaptureID: in.CaptureID, OperationID: in.SourceOperationID, ManifestDigest: in.ManifestDigest}}
		if err := verifyBackupCaptures(ctx, scope, selection, route.Worker.QueryOperation); err != nil {
			return backupSource{}, err
		}
		file, size, err := route.Worker.OpenSavedFiles(ctx, in)
		var fault *rt.Error
		if errors.As(err, &fault) && nodeproto.SavedFileFault(fault.Code) {
			return backupSource{}, &nodeproto.Failure{Code: fault.Code}
		}
		return backupSource{file: file, size: size}, err
	})
}
