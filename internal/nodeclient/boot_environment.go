package nodeclient

import (
	"context"
	"errors"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

var _ rt.BootEnvironmentLauncher = (*Adapter)(nil)

func (a *Adapter) SubmitLaunchEnvironment(ctx context.Context, launch rt.LaunchSubmission, attempt rt.BootEnvironmentAttempt, nonce string, values map[string]string) (rt.OperationReceipt, error) {
	if !a.routeInfo().BootEnvironment {
		return rt.OperationReceipt{}, rt.BootEnvironmentUnavailable()
	}
	encoded := make(map[string][]byte, len(values))
	defer func() {
		for _, data := range encoded {
			clear(data)
		}
	}()
	for key, value := range values {
		encoded[key] = []byte(value)
	}
	out, err := call[nodeproto.BootEnvironment, rt.OperationReceipt](ctx, a, nodeproto.SubmitBootEnvironmentPath,
		nodeproto.BootEnvironment{Launch: launch, Environment: attempt, Nonce: nonce, Values: encoded})
	var refusal *rt.Error
	if errors.As(err, &refusal) && refusal.NativeCode == "E_CAPABILITY_UNSUPPORTED" {
		return rt.OperationReceipt{}, rt.BootEnvironmentUnavailable()
	}
	return out, err
}
