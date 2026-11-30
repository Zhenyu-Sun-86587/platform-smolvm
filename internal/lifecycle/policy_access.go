package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"slices"
	"time"
)

type AccessEndpoint struct {
	Trigger     string
	Revision    int64
	ServiceID   string
	Reauthorize func(context.Context) error
	operationID string
	guest       bool
}
type protectionReceipt struct {
	ID          string `json:"protection_id"`
	Kind        string `json:"kind"`
	State       string `json:"state"`
	Revision    int64  `json:"revision"`
	Wake        string `json:"wake_operation"`
	WakeStage   string `json:"wake_stage"`
	Incarnation string `json:"incarnation_id"`
	Reason      string `json:"reason"`
}

const (
	StatePointWakeFailed         = "STATEPOINT_RESTORE_FAILED"
	PressureEvictedStartRequired = "OOM_PRESSURE_EVICTED"
)

// CheckAccessPrincipal revalidates a live credential before continuing machine access.
func (e *Engine) CheckAccessPrincipal(ctx context.Context, p auth.Principal, machine string) error {
	return e.checkAccessPrincipal(ctx, p, machine, "")
}

func (e *Engine) checkAccessPrincipal(ctx context.Context, p auth.Principal, machine, serviceID string) error {
	var kind, scope string
	err := e.DB.ReadDB().QueryRowContext(ctx, `SELECT c.kind,c.scope_json FROM credentials c JOIN principals p ON p.id=c.principal_id
        WHERE c.id=? AND p.id=? AND p.disabled=0 AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at>?)`,
		p.CredentialID, p.ID, time.Now().UnixMilli()).Scan(&kind, &scope)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrUnauthenticated
	}
	if err != nil {
		return err
	}
	if kind == "client_certificate" {
		var certificate struct {
			ServiceIDs []string `json:"service_ids"`
		}
		if serviceID == "" || p.Scope != (auth.Scope{Access: "tunnel", MachineID: machine}) ||
			json.Unmarshal([]byte(scope), &certificate) != nil || !slices.Contains(certificate.ServiceIDs, serviceID) {
			return auth.ErrForbidden
		}
		var enabled bool
		err := e.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(
            SELECT 1 FROM services WHERE id=? AND machine_id=? AND kind='tcp-mtls' AND enabled=1)`,
			serviceID, machine).Scan(&enabled)
		if err != nil {
			return err
		}
		if !enabled {
			return auth.ErrForbidden
		}
		return nil
	}
	var actual auth.Scope
	if err = json.Unmarshal([]byte(scope), &actual); err != nil {
		return err
	}
	if p.Scope != actual || actual.MachineID != "" && actual.MachineID != machine {
		return auth.ErrForbidden
	}
	return nil
}

// A control reply may be delayed while the Worker finishes a capture phase.
// Read calls and keyed mutations can use the same execution and request again
// before the access deadline. No Guest data has been submitted at this point.
type accessPolicyWorker struct{ policyWorker }

func (w accessPolicyWorker) Lifecycle(ctx context.Context, method, key string, expected workerclient.Execution, payload, into any) error {
	pressureRetried := false
	for {
		err := w.policyWorker.Lifecycle(ctx, method, key, expected, payload, into)
		delay := 100 * time.Millisecond
		if method == "RequestWake" && errors.Is(err, rt.ErrResourcePressure) && !pressureRetried {
			pressureRetried = true
			delay = 250 * time.Millisecond
		} else if !workerclient.RetryDelivery(err) && !errors.Is(err, io.EOF) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), fmt.Errorf("waiting for Worker %s: %w", method, err))
		case <-time.After(delay):
		}
	}
}

func (e *Engine) workerAccess(parent context.Context, p auth.Principal, b registry.Binding, client workerclient.LifecycleControl, entry AccessEndpoint) (registry.Binding, func(), error) {
	var none registry.Binding
	ctx, cancel := context.WithTimeout(parent, time.Duration(e.Config.Gateway.WaitSeconds)*time.Second)
	defer cancel()
	control := accessPolicyWorker{client}
	id, err := registry.NewID("access-")
	if err != nil {
		return none, nil, err
	}
	ack := protectionReceipt{}
	scope := WorkerExecution(b)
	enteredStopped := b.PowerState == registry.PowerStopped
	assigned := false
	var wakeHeld bool
	var linkedWake string
	var observedStatus bool
	waiter, _ := client.(rt.OperationWaiter)
	wait := func() error {
		if waiter != nil && ack.Revision > 0 {
			_, err := waiter.WaitOperationChange(ctx, rt.OperationChange{
				OperationID: id, InstanceID: scope.InstanceID, Revision: ack.Revision,
				Access: &rt.AccessChange{Principal: p.ID, WakeStage: ack.WakeStage},
			})
			if err == nil {
				return nil
			}
			var fault *workerclient.Fault
			if errors.Is(err, rt.ErrUnsupported) || errors.As(err, &fault) && fault.Code == "E_INVALID_REQUEST" {
				waiter = nil
			}
		}
		change := e.DB.OperationChanges()
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-change:
			return nil
		case <-timer.C:
			return nil
		}
	}
	reauthorize := func() error {
		if !entry.guest {
			if err := e.checkAccessPrincipal(ctx, p, b.MachineID, entry.ServiceID); err != nil {
				return err
			}
		}
		if entry.Reauthorize != nil {
			return entry.Reauthorize(ctx)
		}
		return nil
	}
	request := func(ctx context.Context, method, key string, args map[string]any, out *protectionReceipt) error {
		args["principal"] = p.ID
		args["protection_id"] = id
		return control.Lifecycle(ctx, method, key, scope, args, out)
	}
	read := func(ctx context.Context) (protectionReceipt, error) {
		var current protectionReceipt
		err := request(ctx, "QueryProtection", "", map[string]any{}, &current)
		return current, err
	}
	var release func()
	defer func() {
		if !assigned && release != nil {
			release()
		}
	}()
	for {
		m, err := e.DB.GetMachine(ctx, b.MachineID)
		if err != nil {
			return none, nil, err
		}
		if m.CurrentBinding == nil || m.CurrentBinding.ID != b.ID || m.DeletedAt != nil {
			return none, nil, registry.ErrGeneration
		}
		if err := e.DB.CheckMigrationBindingAccess(ctx, *m.CurrentBinding); err != nil {
			return none, nil, err
		}
		b = *m.CurrentBinding
		if pressureEvictedBinding(b) {
			return none, nil, pressureEvictedFailure()
		}
		var st WorkerLifecycleStatus
		if !observedStatus && ack.ID == "" && b.PowerState == registry.PowerRunning && b.ExecutionEpoch > 0 {
			// A newly published launch (including a warm Fork) can serve
			// Guest Exec before its per-binding lifecycle policy is installed.
			if _, err := e.ApplyMachinePolicy(ctx, b, control); err != nil {
				return none, nil, err
			}
			execution := WorkerExecution(b)
			st = WorkerLifecycleStatus{Instance: execution.InstanceID, Incarnation: execution.IncarnationID,
				Epoch: execution.Epoch, Revision: execution.Epoch*2 - 1, Power: "RUNNING"}
		} else {
			st, err = e.ObservePolicy(ctx, b, control)
			if err != nil {
				return none, nil, err
			}
		}
		observedStatus = true
		if st.Power == "STOPPED" && st.StopReason == registry.ReasonOOMPressureEvicted {
			return none, nil, pressureEvictedFailure()
		}
		if b.PowerState == registry.PowerHibernated && (st.Power == "STOPPED" ||
			st.Power == "HIBERNATED" && st.StatePoint != b.LastCaptureID) {
			return none, nil, &Failure{StatePointWakeFailed, "Worker cannot confirm the binding's saved execution"}
		}
		if st.Power == "HIBERNATED" && b.PowerState != registry.PowerHibernated &&
			st.Decision != nil && st.Decision.ID != "" && st.Decision.Stage == "completed" {
			adapter, err := e.ForBinding(b)
			if err != nil {
				return none, nil, err
			}
			if err = e.projectAutoPower(ctx, b, adapter, st, st.Decision.ID, entry.operationID); err != nil {
				return none, nil, err
			}
			continue
		}
		scope = st.Execution()
		if ack.ID == "" {
			if err = reauthorize(); err != nil {
				return none, nil, err
			}
			args := map[string]any{"reason": entry.Trigger, "trigger": entry.Trigger,
				"expected_binding_revision": st.Revision, "authorization_revision": 1, "endpoint_revision": entry.Revision}
			if st.Power == "STOPPED" {
				if err := e.checkColdWakeBootEnvironment(ctx, b); err != nil {
					return none, nil, err
				}
				if !enteredStopped {
					return none, nil, &Failure{Code: "STATE_CONFLICT", Message: "execution stopped while access was pending"}
				}
				policy, err := e.DB.LifecyclePolicy(ctx, m.ID)
				if err != nil {
					return none, nil, err
				}
				if !policy.Desired.Wake.ColdStart {
					return none, nil, &Failure{Code: "SERVICE_NOT_READY", Message: "cold wake is disabled"}
				}
				if st.Epoch == 0 {
					if !st.FirstLaunchSupported {
						return none, nil, &Failure{Code: "SERVICE_NOT_READY", Message: "this Worker requires an explicit first start"}
					}
					plan, err := e.FirstSystemLaunch(ctx, m, b)
					if err != nil {
						return none, nil, err
					}
					args["first_launch"] = plan
				}
			}
			// A stable wake demand also covers an observed Running source that may
			// cross a hibernate decision between status and admission.
			wakeKind := ""
			if st.Power == "HIBERNATED" {
				wakeKind = rt.VMRestore
			} else if st.Power == "STOPPED" {
				wakeKind = rt.Launch
			}
			if release == nil {
				a, held, err := e.registerConnection(ctx, b, id, p.ID, scope, wakeKind)
				if err != nil {
					return none, nil, err
				}
				wakeHeld = held
				release = e.connectionRelease(a, client)
			} else if wakeKind != "" && !wakeHeld {
				wakeHeld, err = e.DB.BeginAccessWake(ctx, id, b, st.Epoch, wakeKind)
				if err != nil {
					return none, nil, err
				}
			}
			err = request(ctx, "RequestWake", id+"-admit", args, &ack)
			if err != nil {
				var fault *workerclient.Fault
				if errors.As(err, &fault) && (fault.Code == "E_STALE_EXECUTION" || fault.Code == "E_STALE_REVISION") {
					continue
				}
				return none, nil, err
			}
		} else {
			ack, err = read(ctx)
			if err != nil {
				return none, nil, err
			}
		}
		if wakeHeld && ack.ID == id && ack.Wake != "" && ack.Wake != linkedWake {
			if err := e.DB.ObserveAccessWakeDecision(ctx, id, ack.Wake); err != nil {
				return none, nil, err
			}
			linkedWake = ack.Wake
		}
		if ack.State == "released" {
			switch ack.Reason {
			case "statepoint_restore_failed":
				return none, nil, &Failure{StatePointWakeFailed, "Worker could not restore the saved execution"}
			case "resource_pressure":
				return none, nil, rt.ErrResourcePressure
			case registry.ReasonOOMPressureEvicted:
				return none, nil, pressureEvictedFailure()
			}
			return none, nil, auth.ErrForbidden
		}
		if ack.Kind == "wake" && st.Power != "RUNNING" {
			if err = reauthorize(); err != nil {
				return none, nil, err
			}
		}
		if ack.Wake != "" && ack.Kind == "wake" && st.Power == "RUNNING" {
			allowed := reauthorize()
			err = request(ctx, "AuthorizeWakeActivation", fmt.Sprintf("%s-confirm-%d", id, ack.Revision), map[string]any{"expected_revision": ack.Revision,
				"wake_operation": ack.Wake, "authorized": allowed == nil, "authorization_revision": 1, "endpoint_revision": entry.Revision}, &ack)
			if allowed != nil {
				return none, nil, allowed
			}
			if err != nil {
				var fault *workerclient.Fault
				if !errors.As(err, &fault) || (fault.Code != "E_STATE_CONFLICT" && fault.Code != "E_STALE_REVISION") {
					return none, nil, err
				}
			}
		}
		if ack.Kind == "hold" && ack.State == "active" && ack.Incarnation == scope.IncarnationID && st.Power == "RUNNING" {
			if b.ExecutionEpoch != scope.Epoch || b.IncarnationID != scope.IncarnationID || b.PowerState != registry.PowerRunning {
				adapter, err := e.ForBinding(b)
				if err != nil {
					return none, nil, err
				}
				if err = e.projectAutoPower(ctx, b, adapter, st, ack.Wake, entry.operationID); err != nil && !errors.Is(err, registry.ErrStaleObservation) {
					return none, nil, err
				}
				fresh, err := e.DB.GetMachine(ctx, m.ID)
				if err != nil {
					return none, nil, err
				}
				if fresh.CurrentBinding == nil || fresh.CurrentBinding.ID != b.ID || fresh.DeletedAt != nil {
					return none, nil, registry.ErrGeneration
				}
				if WorkerExecution(*fresh.CurrentBinding) != scope || fresh.CurrentBinding.PowerState != registry.PowerRunning {
					if err := wait(); err != nil {
						return none, nil, err
					}
					continue
				}
				b = *fresh.CurrentBinding
			}
			if err = reauthorize(); err != nil {
				return none, nil, err
			}
			assigned = true
			return b, release, nil
		}
		if err := wait(); err != nil {
			return none, nil, err
		}
	}
}

// Confirm a Worker automatic transition with the same native receipt and live
// inventory used by explicit platform operations before updating the binding.
func (e *Engine) projectAutoPower(ctx context.Context, b registry.Binding, adapter rt.Adapter, st WorkerLifecycleStatus, operation, owner string) error {
	if st.Power == "STOPPED" && st.StopReason == registry.ReasonOOMPressureEvicted {
		return e.projectPressureStop(ctx, b, adapter, st, operation, owner)
	}
	control, ok := adapter.(rt.StatePointControl)
	if !ok {
		return rt.ErrUnsupported
	}
	if st.Power == "HIBERNATED" && operation != "" {
		op, err := control.QueryOperation(ctx, operation)
		if err != nil {
			return err
		}
		if op.Phase != "COMPLETED" || op.InstanceID != st.Instance || op.BundleDigest != b.RuntimeBundleID ||
			op.Kind != "hibernate" || op.StatePoint == nil || op.StatePoint.Phase != "hibernated" || !op.StatePoint.SourceReleased ||
			op.ExpectedExecutionEpoch != b.ExecutionEpoch || op.StatePoint.CaptureID != st.StatePoint || !statePointDigestValid(op.StatePoint.ManifestDigest) {
			return registry.ErrStaleObservation
		}
		target, err := control.DiscoverLaunchBinding(ctx, b.RuntimeName)
		if err != nil {
			return err
		}
		if target.IncarnationID != nil || target.InstanceID != st.Instance || target.ExecutionEpoch != st.Epoch {
			return registry.ErrStaleObservation
		}
		x := nativeObservation(b, b.ExecutionRef(), registry.PowerHibernated, "")
		x.ExpectedPowerState = b.PowerState
		x.Native.HibernatedCapture = st.StatePoint
		if st.Decision != nil && st.Decision.ID == operation && st.Decision.Origin == "pressure" && st.Decision.Kind == "hibernate" {
			if st.Decision.Stage != "completed" || op.OperationID != operation || op.RouteID != "deep" ||
				op.ExpectedIncarnationID == nil || *op.ExpectedIncarnationID != b.IncarnationID {
				return registry.ErrStaleObservation
			}
			x.StateReason = JSON(registry.ReasonPressureHibernate)
		}
		x.RuntimeIdentity = nil
		return e.DB.ObserveOwnedMachine(ctx, b.ID, owner, x)
	}
	if st.Power == "RUNNING" && st.Incarnation != "" && (st.Epoch > b.ExecutionEpoch ||
		(st.Epoch == b.ExecutionEpoch && st.Incarnation == b.IncarnationID && b.PowerState == registry.PowerStandby)) {
		current, err := control.DiscoverExecution(ctx, b.RuntimeName)
		if err != nil {
			return err
		}
		if current.InstanceID != st.Instance || current.ExecutionEpoch != st.Epoch || current.IncarnationID != st.Incarnation {
			return registry.ErrStaleObservation
		}
		inv, err := control.NativeInventory(ctx, current)
		if err != nil {
			return err
		}
		vm := inv.Execution
		if vm.ExecutionRef != current || vm.BundleDigest != b.RuntimeBundleID || vm.Phase != "registered" || vm.PIDStartTime <= 0 || vm.PID <= 0 || vm.HostBootID == "" || inv.Inventory.SourceDisposition != "RUNNING" {
			return registry.ErrStaleObservation
		}
		if current == b.ExecutionRef() {
			if !inv.ManagedStandby() {
				return registry.ErrStaleObservation
			}
			x := nativeObservation(b, current, registry.PowerRunning, b.RuntimeBundleID+"/"+inv.Inventory.Protocol)
			x.RuntimeIdentity = JSON(rt.Identity{BootID: JSON(vm.HostBootID), PID: JSON(vm.PID), StartTime: JSON(vm.PIDStartTime)})
			x.Native.ForkCapabilities = observedForkCapabilities(inv)
			x.Native.ForkStorage = inv.ForkStorage()
			return e.DB.ObserveOwnedMachine(ctx, b.ID, owner, x)
		}
		// A concurrent access can journal a newer authorization decision.
		// The registered VMM identifies the actual launch or restore receipt.
		if vm.LastOperationID != "" {
			operation = vm.LastOperationID
		}
		if operation == "" {
			return registry.ErrStaleObservation
		}
		op, err := control.QueryOperation(ctx, operation)
		if err != nil {
			return err
		}
		if op.Phase != "COMPLETED" || op.InstanceID != st.Instance || op.BundleDigest != b.RuntimeBundleID ||
			op.Execution == nil || *op.Execution != current ||
			(op.Kind != "launch" && (op.StatePoint == nil || op.StatePoint.ActivationDecision != "commit" || op.StatePoint.Stage != "released")) {
			return registry.ErrStaleObservation
		}
		profile := ""
		if inv.ManagedStandby() {
			profile = b.RuntimeBundleID + "/" + inv.Inventory.Protocol
		}
		x := nativeObservation(b, current, registry.PowerRunning, profile)
		x.Native.VerifiedLaunch = op.Kind == "launch"
		x.Native.VerifiedRestore = !x.Native.VerifiedLaunch
		x.Native.StopBarrier = &inv.Inventory.StopBarrier
		x.Native.ForkCapabilities = observedForkCapabilities(inv)
		x.Native.ForkStorage = inv.ForkStorage()
		x.RuntimeIdentity = JSON(rt.Identity{BootID: JSON(vm.HostBootID), PID: JSON(vm.PID), StartTime: JSON(vm.PIDStartTime)})
		return e.DB.ObserveOwnedMachine(ctx, b.ID, owner, x)
	}
	return nil
}

func pressureEvictedBinding(b registry.Binding) bool {
	var reason string
	return b.PowerState == registry.PowerStopped && json.Unmarshal(b.StateReason, &reason) == nil && reason == registry.ReasonOOMPressureEvicted
}

func pressureEvictedFailure() error {
	return &Failure{PressureEvictedStartRequired, "Worker stopped this execution under memory pressure. Start the machine explicitly to run it again."}
}

func (e *Engine) projectPressureStop(ctx context.Context, b registry.Binding, adapter rt.Adapter, st WorkerLifecycleStatus, operation, owner string) error {
	control, ok := adapter.(rt.NativeStopControl)
	if !ok {
		return rt.ErrUnsupported
	}
	source := b.ExecutionRef()
	if st.Decision == nil || st.Decision.ID != operation || operation == "" ||
		st.Decision.Kind != "stop" || st.Decision.Origin != "pressure" || st.Decision.Stage != "completed" ||
		st.Instance != source.InstanceID || st.Epoch != source.ExecutionEpoch || st.Incarnation != "" ||
		(b.PowerState != registry.PowerRunning && b.PowerState != registry.PowerStandby) {
		return registry.ErrStaleObservation
	}
	op, err := control.QueryOperation(ctx, operation)
	if err != nil {
		return err
	}
	if op.OperationID != operation || op.InstanceID != source.InstanceID || op.RouteID != "deep" ||
		op.BundleDigest != b.RuntimeBundleID || op.ExpectedExecutionEpoch != source.ExecutionEpoch ||
		op.ExpectedIncarnationID == nil || *op.ExpectedIncarnationID != source.IncarnationID || op.Revision < 1 ||
		op.Kind != "stop" || op.Phase != "COMPLETED" || op.Decision != "NONE" || op.Execution != nil ||
		op.Native == nil || op.Native.Stage != "complete" || op.Native.Mode != "managed" ||
		op.Native.SourceDisposition != string(registry.SourceExited) {
		return registry.ErrStaleObservation
	}
	target, err := control.DiscoverLaunchBinding(ctx, b.RuntimeName)
	if err != nil {
		return err
	}
	if target.IncarnationID != nil || target.InstanceID != source.InstanceID || target.ExecutionEpoch != source.ExecutionEpoch {
		return registry.ErrStaleObservation
	}
	x := nativeObservation(b, source, registry.PowerStopped, "")
	x.ExpectedPowerState = b.PowerState
	x.Native.VerifiedStop, x.Native.PressureEvicted = true, true
	x.RuntimeIdentity = nil
	x.Ports = JSON([]rt.Port{})
	x.GuestManagementEvidence = JSON(map[string]any{})
	x.StateReason = JSON(registry.ReasonOOMPressureEvicted)
	return e.DB.ObserveOwnedMachine(ctx, b.ID, owner, x)
}
