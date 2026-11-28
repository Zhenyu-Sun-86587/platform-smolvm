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
	if in.Migration != nil {
		return s.submitMigrationBootEnvironment(ctx, scope, route, in)
	}
	if in.Launch == nil {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	launch := *in.Launch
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

func (s *Server) submitMigrationBootEnvironment(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.BootEnvironment) (rt.OperationReceipt, error) {
	request := in.Migration
	ticket := request.Ticket
	if in.Launch != nil || ticket.Mode != rt.MigrationCold {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	step := rt.MigrationStepRequest{Ticket: ticket, Step: rt.MigrationPreflightTarget}
	if !request.Probe {
		step.BootEnvironment = &in.Environment
	}
	if err := s.migrationScope(scope, route, nodeproto.MigrationStep{Request: step, TicketDigest: ticket.Digest()}); err != nil {
		return rt.OperationReceipt{}, err
	}
	delivery, ok := route.Adapter.(rt.MigrationBootEnvironmentLauncher)
	if !ok {
		return rt.OperationReceipt{}, nativeRefused("E_CAPABILITY_UNSUPPORTED")
	}
	if request.Probe {
		if len(in.Values) != 0 || in.Nonce != "" || in.Environment != (rt.BootEnvironmentAttempt{}) {
			return rt.OperationReceipt{}, rt.ErrInvalid
		}
		err := delivery.CheckMigrationBootEnvironment(ctx, ticket)
		var unsupported *rt.CapabilityError
		if errors.As(err, &unsupported) || errors.Is(err, rt.ErrUnsupported) {
			err = nativeRefused("E_CAPABILITY_UNSUPPORTED")
		}
		return rt.OperationReceipt{}, err
	}
	if len(in.Values) == 0 || in.Nonce == "" {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	values := make(map[string]string, len(in.Values))
	defer clear(values)
	for key, value := range in.Values {
		values[key] = string(value)
	}
	receipt, err := delivery.SubmitMigrationBootEnvironment(ctx, ticket, in.Environment, in.Nonce, values)
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	if !ticket.BootDelivery().Matches(ticket, receipt, in.Environment) {
		return rt.OperationReceipt{}, uncertain()
	}
	return receipt, nil
}
