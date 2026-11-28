package registry

import (
	"encoding/json"

	rt "sandbox-platform/internal/runtime"
)

const ManagedAutomationSnapshotCancelling = "automation_snapshot_cancelling"

func IsManagedAutomationSnapshot(op Operation) bool {
	var request struct {
		ManagedAutomations bool `json:"managed_automations"`
	}
	return op.Kind == rt.VMSnapshot && json.Unmarshal(op.Request, &request) == nil && request.ManagedAutomations
}

func verifiedManagedAutomationSnapshotCancellation(op Operation, step TransitionRequest) bool {
	return IsManagedAutomationSnapshot(op) && op.Stage == ManagedAutomationSnapshotCancelling &&
		oneOf(op.State, Dispatching, Observing) && oneOf(op.Effect, EffectNone, EffectUnknown) &&
		step.State == Cancelled && step.Stage == "completed" && step.Effect == EffectNone
}
