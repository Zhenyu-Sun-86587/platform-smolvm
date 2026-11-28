package nodegateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) registerBootEnvironment(mux *http.ServeMux) {
	scopedRPC(s, mux, nodeproto.SubmitBootEnvironmentPath, s.submitBootEnvironment)
}

func (s *Server) submitBootEnvironment(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.BootEnvironment) (rt.OperationReceipt, error) {
	for _, value := range in.Values {
		defer clear(value)
	}
	launch := in.Launch
	id := launch.OperationID
	if !nodeproto.ValidID(id) || !nodeproto.ValidDigest(launch.RequestDigest) || !nodeproto.ValidDigest(in.Environment.Commitment) || len(in.Values) == 0 {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	if err := validateLaunch(route, launch); err != nil {
		return rt.OperationReceipt{}, err
	}
	if launch.Expected.InstanceID != nodeproto.ManagedInstanceID(scope.LocalInstanceID, launch.Parameters.Name) {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	launcher, err := require[rt.NativeLauncher](route)
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	delivery, ok := route.Adapter.(rt.BootEnvironmentLauncher)
	if !ok {
		return rt.OperationReceipt{}, rt.ErrUnsupported
	}
	metadata, err := json.Marshal(struct {
		Launch      rt.LaunchSubmission       `json:"launch"`
		Environment rt.BootEnvironmentAttempt `json:"environment"`
	}{launch, in.Environment})
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	command := bindingCommand(launch.Expected, launch.Kind, launch.RequestDigest)
	command.Route = scope
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(metadata))
	entry, _, err := s.journal.begin(ctx, id, submitStep, command, digest, launch.Expected.ExecutionEpoch == 0, true)
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	if entry.Refusal != "" {
		return rt.OperationReceipt{}, nativeRefused(entry.Refusal)
	}
	if entry.Receipt != nil && entry.Receipt.Phase != "NEW" {
		return *entry.Receipt, nil
	}

	values := make(map[string]string, len(in.Values))
	for key, value := range in.Values {
		values[key] = string(value)
	}
	// Worker admission binds this one body commitment to the same operation.
	// Replays may refill a restarted Serve while the original receipt is NEW.
	dispatch, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	receipt, err := delivery.SubmitLaunchEnvironment(dispatch, launch, in.Environment, in.Nonce, values)
	if err != nil || !command.verifies(id, receipt) {
		var capability *rt.CapabilityError
		var fault *rt.Error
		var refusal string
		switch {
		case errors.As(err, &capability):
			refusal = "E_CAPABILITY_UNSUPPORTED"
		case errors.As(err, &fault) && nodeproto.NativeRefusal(fault.NativeCode):
			refusal = fault.NativeCode
		}
		receipt, err = launcher.QueryOperation(dispatch, id)
		if refusal != "" && nativeNotFound(err) {
			if err := s.journal.refuse(dispatch, id, submitStep, refusal); err != nil {
				return rt.OperationReceipt{}, uncertain()
			}
			return rt.OperationReceipt{}, nativeRefused(refusal)
		}
	}
	if err != nil || !command.verifies(id, receipt) {
		return rt.OperationReceipt{}, uncertain()
	}
	persist, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer done()
	if err := s.journal.remember(persist, id, submitStep, receipt); err != nil {
		return rt.OperationReceipt{}, uncertain()
	}
	return receipt, nil
}
