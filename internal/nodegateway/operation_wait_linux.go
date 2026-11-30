package nodegateway

import (
	"context"
	"net/http"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) registerOperationWait(mux *http.ServeMux) {
	// A long poll never consumes command or bulk transfer capacity.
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
