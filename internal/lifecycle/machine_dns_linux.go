package lifecycle

import (
	"context"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

func privateMachineDNSName(name string) string {
	return SanitizeGuestHostname(name) + ".machine.private"
}

func (e *Engine) reconcilePrivateMachineDNS(ctx context.Context, m registry.Machine, b registry.Binding, adapter rt.Adapter, status WorkerLifecycleStatus) {
	if !status.PrivateMachineDNS || status.Power != "RUNNING" || status.Execution() != WorkerExecution(b) {
		return
	}
	name := privateMachineDNSName(m.Name)
	if status.MachineDNSName == name {
		return
	}
	current, err := e.DB.GetMachine(ctx, m.ID)
	if err != nil || current.DeletedAt != nil || current.Name != m.Name ||
		current.CurrentBinding == nil || current.CurrentBinding.ID != b.ID || current.CurrentBinding.ExecutionRef() != b.ExecutionRef() {
		return
	}
	if worker := workerclient.PrivateDNSForAdapter(adapter, b.RuntimeBundleID); worker != nil {
		// The next Worker observation repeats a lost update using the same
		// binding, so a delayed call cannot rename a replacement VM.
		_, _ = worker.SetPrivateMachineDNS(ctx, workerclient.PrivateDNSRequest{Expected: status.Execution(), Name: name})
	}
}
