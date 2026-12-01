package nodegateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) registerVolumeRPC(mux *http.ServeMux) {
	rpc(s, mux, nodeproto.VolumeConsumerPath, func(ctx context.Context, route Route, in nodeproto.Name) (rt.ExecutionRef, error) {
		consumer, err := require[rt.VolumeConsumerResolver](route)
		if err != nil {
			return rt.ExecutionRef{}, err
		}
		ref, err := consumer.DiscoverVolumeConsumer(ctx, in.Name)
		if errors.Is(err, rt.ErrVolumeRequiresStopped) {
			return rt.ExecutionRef{}, nativeRefused("E_VOLUME_REQUIRES_STOPPED")
		}
		return ref, err
	})
	scopedRPC(s, mux, nodeproto.VolumeObservePath, func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.VolumeLookup) (rt.VolumeObservation, error) {
		if !nodeproto.ValidID(in.VolumeID) || !nodeproto.ValidID(in.OwnerID) {
			return rt.VolumeObservation{}, rt.ErrInvalid
		}
		control, err := require[rt.VolumeControl](route)
		if err != nil {
			return rt.VolumeObservation{}, err
		}
		out, err := control.ObserveVolume(ctx, in.VolumeID, in.OwnerID)
		if err == nil && !nodeproto.VolumeMatches(scope, in, out) {
			return rt.VolumeObservation{}, &nodeproto.Failure{Code: nodeproto.CodeRoute}
		}
		return out, err
	})
	serverRPC(s, mux, nodeproto.VolumeApplyPath, s.storage, 130*time.Second, true, s.applyVolume)
}

func validateVolume(in nodeproto.VolumeMutation) error {
	if !nodeproto.ValidID(in.VolumeID) || !nodeproto.ValidID(in.OwnerID) ||
		!nodeproto.ValidID(in.OperationID) || !nodeproto.ValidDigest(in.RequestDigest) || in.ExpectedRevision < 0 {
		return rt.ErrInvalid
	}
	c := in.Command
	for _, id := range []string{c.SourceSnapshotID, c.SnapshotID, c.AttachmentID, c.InstanceID, c.DeviceKey} {
		if id != "" && !nodeproto.ValidID(id) {
			return rt.ErrInvalid
		}
	}
	hasCapacity := c.CapacityBytes > 0 && c.CapacityBytes%512 == 0
	hasConsumer := c.InstanceID != "" && c.ExecutionEpoch != nil && *c.ExecutionEpoch >= 0 && c.AttachmentID != ""
	switch c.Action {
	case "create":
		if in.ExpectedRevision == 0 && hasCapacity &&
			(c.Lifecycle == "persistent" || c.Lifecycle == "ephemeral" || c.Lifecycle == "machine") {
			return nil
		}
	case "grow":
		if in.ExpectedRevision > 0 && hasCapacity {
			return nil
		}
	case "snapshot", "drop_snapshot":
		if in.ExpectedRevision > 0 && c.SnapshotID != "" {
			return nil
		}
	case "attach":
		if in.ExpectedRevision > 0 && hasConsumer && c.DeviceKey != "" && c.DeviceKey != "root" &&
			(c.CapturePolicy == "include" || c.CapturePolicy == "external") &&
			((c.Mode == "ro" && c.SnapshotID != "" && (c.ForkPolicy == "share_immutable" || c.ForkPolicy == "reject")) ||
				(c.Mode == "rw" && c.SnapshotID == "" && (c.ForkPolicy == "clone" || c.ForkPolicy == "reject"))) {
			return nil
		}
	case "detach":
		if in.ExpectedRevision > 0 && hasConsumer {
			return nil
		}
	case "delete":
		if in.ExpectedRevision > 0 {
			return nil
		}
	}
	return rt.ErrInvalid
}

func (s *Server) applyVolume(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.VolumeMutation) (rt.VolumeReceipt, error) {
	var noReceipt rt.VolumeReceipt
	if err := validateVolume(in); err != nil {
		return noReceipt, err
	}
	control, err := require[rt.VolumeControl](route)
	if err != nil {
		return noReceipt, err
	}
	if in.Command.InstanceID != "" && !nodeproto.OwnsManagedInstance(scope.LocalInstanceID, in.Command.InstanceID) {
		return noReceipt, rt.ErrInvalid
	}
	action := in.Command.Action
	if gate := s.state.allows(action == "create", action == "attach" || action == "grow"); gate != nil {
		backend, err := require[rt.NativeControl](route)
		if err != nil {
			return noReceipt, err
		}
		prior, err := backend.QueryOperation(ctx, in.OperationID)
		if nativeNotFound(err) {
			return noReceipt, gate
		}
		if err != nil || prior.Kind != "catalog" || prior.RouteID != "deep" || prior.BundleDigest != scope.BundleDigest ||
			prior.InstanceID != in.VolumeID || prior.OperationID != in.OperationID || prior.RequestDigest != in.RequestDigest ||
			prior.Phase != "COMPLETED" && prior.Phase != "ABORTED" {
			return noReceipt, uncertain()
		}
	}
	command, err := json.Marshal(in.Command)
	if err != nil {
		return noReceipt, err
	}
	id := in.OperationID
	dispatch, cancel := context.WithTimeout(context.WithoutCancel(ctx), 128*time.Second)
	defer cancel()
	out, err := control.ApplyVolume(dispatch, rt.VolumeMutation{
		OperationID: id, RequestDigest: in.RequestDigest, VolumeID: in.VolumeID, OwnerID: in.OwnerID,
		ExpectedRevision: in.ExpectedRevision, Command: command,
	})
	if code := refusalCode(err); code != "" {
		return noReceipt, nativeRefused(code)
	}
	target := nodeproto.VolumeLookup{VolumeID: in.VolumeID, OwnerID: in.OwnerID}
	if err != nil || out.Schema != "VolumeOperation/1" || out.OperationID != id || !nodeproto.VolumeMatches(scope, target, out.Volume) {
		return noReceipt, uncertain()
	}
	return out, nil
}
