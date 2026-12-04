package registry

import (
	"encoding/json"

	rt "sandbox-platform/internal/runtime"
)

const ManagedAutomationSnapshotCancelling = "automation_snapshot_cancelling"

func IsManagedAutomationSnapshot(op Operation) bool {
	if op.Kind != rt.VMSnapshot {
		return false
	}
	var request struct {
		ManagedAutomations *bool `json:"managed_automations"`
	}
	if json.Unmarshal(op.Request, &request) != nil {
		return false
	}
	if request.ManagedAutomations != nil {
		return *request.ManagedAutomations
	}
	var dispatch struct {
		Gate *json.RawMessage `json:"managed_automation_snapshot"`
	}
	return json.Unmarshal(op.Dispatch, &dispatch) == nil && dispatch.Gate != nil
}

func verifiedManagedAutomationSnapshotCancellation(op Operation, step TransitionRequest) bool {
	return IsManagedAutomationSnapshot(op) && op.Stage == ManagedAutomationSnapshotCancelling &&
		oneOf(op.State, Dispatching, Observing) && oneOf(op.Effect, EffectNone, EffectUnknown) &&
		step.State == Cancelled && step.Stage == "completed" && step.Effect == EffectNone
}
