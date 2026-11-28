package nodeclient

import (
	"context"
	"errors"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

var _ rt.BootEnvironmentLauncher = (*Adapter)(nil)
var _ rt.MigrationBootEnvironmentLauncher = (*Adapter)(nil)

func (a *Adapter) SubmitLaunchEnvironment(ctx context.Context, launch rt.LaunchSubmission, attempt rt.BootEnvironmentAttempt, nonce string, values map[string]string) (rt.OperationReceipt, error) {
	return a.submitBootEnvironment(ctx, nodeproto.BootEnvironment{Launch: &launch, Environment: attempt, Nonce: nonce}, values)
}

func (a *Adapter) CheckMigrationBootEnvironment(ctx context.Context, ticket rt.MigrationTicket) error {
	_, err := a.submitBootEnvironment(ctx, nodeproto.BootEnvironment{
		Migration: &nodeproto.MigrationBootEnvironment{Ticket: ticket, Probe: true},
	}, nil)
	return err
}

func (a *Adapter) SubmitMigrationBootEnvironment(ctx context.Context, ticket rt.MigrationTicket, attempt rt.BootEnvironmentAttempt, nonce string, values map[string]string) (rt.OperationReceipt, error) {
	return a.submitBootEnvironment(ctx, nodeproto.BootEnvironment{
		Migration: &nodeproto.MigrationBootEnvironment{Ticket: ticket}, Environment: attempt, Nonce: nonce,
	}, values)
}

func (a *Adapter) submitBootEnvironment(ctx context.Context, in nodeproto.BootEnvironment, values map[string]string) (rt.OperationReceipt, error) {
	if !a.routeInfo().BootEnvironment {
		return rt.OperationReceipt{}, rt.BootEnvironmentUnavailable()
	}
	in.Values = make(map[string][]byte, len(values))
	defer func() {
		for _, data := range in.Values {
			clear(data)
		}
	}()
	for key, value := range values {
		in.Values[key] = []byte(value)
	}
	out, err := call[nodeproto.BootEnvironment, rt.OperationReceipt](ctx, a, nodeproto.SubmitBootEnvironmentPath, in)
	var refusal *rt.Error
	if errors.As(err, &refusal) && refusal.NativeCode == "E_CAPABILITY_UNSUPPORTED" {
		return rt.OperationReceipt{}, rt.BootEnvironmentUnavailable()
	}
	return out, err
}
