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
	// PublicIngress uses the gateway's revision-checked admission instead of a user credential.
	PublicIngress bool
	// WakeWait records access wait time when the binding was asleep on entry.
	WakeWait    *time.Duration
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
	Epoch       int64  `json:"execution_epoch"`
	Instance    string `json:"instance_id"`
	Reason      string `json:"reason"`
}

const (
	StatePointWakeFailed         = "STATEPOINT_RESTORE_FAILED"
	PressureEvictedStartRequired = "OOM_PRESSURE_EVICTED"
	RawIngressTrigger            = "raw_ingress"
)

// CheckAccessPrincipal revalidates a live credential before continuing machine access.
func (e *Engine) CheckAccessPrincipal(ctx context.Context, p auth.Principal, machine string) error {
	return e.checkAccessPrincipal(ctx, p, machine, "")
}

func (e *Engine) checkAccessPrincipal(ctx context.Context, p auth.Principal, machine, serviceID string) error {
	var kind, scope, keyOrganization string
	err := e.DB.ReadDB().QueryRowContext(ctx, `SELECT c.kind,c.scope_json,COALESCE(k.organization_id,'') FROM credentials c JOIN principals p ON p.id=c.principal_id
		LEFT JOIN organization_keys k ON k.credential_id=c.id
        WHERE c.id=? AND p.id=? AND p.disabled=0 AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at>?) AND `+auth.MachineTokenIssuerActive,
		p.CredentialID, p.ID, time.Now().UnixMilli()).Scan(&kind, &scope, &keyOrganization)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrUnauthenticated
	}
	if err != nil {
		return err
	}
	if machine != "" {
		organizationID, viewer := p.OrganizationID, p.ID
		if keyOrganization != "" {
			if organizationID != "" && organizationID != keyOrganization {
				return auth.ErrForbidden
			}
			organizationID, viewer = keyOrganization, ""
		} else if organizationID == "" {
			// Durable internal jobs retain the machine's organization even if
			// their submitting device later switches.
			ownership, err := e.DB.MachineOwnership(ctx, machine)
			if err != nil {
				return err
			}
			organizationID = ownership.OrganizationID
		}
		visible, err := e.DB.MachineVisible(ctx, machine, organizationID, viewer)
		if err != nil {
			return err
		}
		if !visible {
			return registry.ErrNotFound
		}
	}
	if kind == "client_certificate" {
		var certificate struct {
			ServiceIDs []string `json:"service_ids"`
		}
		if serviceID == "" || !p.Scope.Equal(auth.Scope{Access: "tunnel", MachineID: machine}) ||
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
	if !p.Scope.Equal(actual) || !actual.IncludesMachine(machine) {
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
	// The protection label is used only by the Worker's wake and hold protocol.
	protectionPrincipal := p.ID
	if entry.PublicIngress {
		protectionPrincipal = "public-ingress"
	}
	id, err := registry.NewID("access-")
	if err != nil {
		return none, nil, err
	}
	reauthorize := func() error {
		if !entry.guest && !entry.PublicIngress {
			if err := e.checkAccessPrincipal(ctx, p, b.MachineID, entry.ServiceID); err != nil {
				return err
			}
		}
		if entry.Reauthorize != nil {
			return entry.Reauthorize(ctx)
		}
		return nil
	}
	current := func() (registry.Machine, error) {
		m, err := e.DB.GetMachine(ctx, b.MachineID)
		if err != nil {
			return m, err
		}
		if m.CurrentBinding == nil || m.CurrentBinding.ID != b.ID || m.DeletedAt != nil {
			return m, registry.ErrGeneration
		}
		b = *m.CurrentBinding
		if pressureEvictedBinding(b) {
			return m, pressureEvictedFailure()
		}
		return m, e.DB.CheckMigrationBindingAccess(ctx, b)
	}
	var release func()
	accepted := false
	defer func() {
		if !accepted && release != nil {
			release()
		}
	}()
	call := func(method, key string, scope workerclient.Execution, args map[string]any, out *protectionReceipt) error {
		args["principal"], args["protection_id"] = protectionPrincipal, id
		err := control.Lifecycle(ctx, method, key, scope, args, out)
		if err == nil && (out.ID != id || out.Instance != scope.InstanceID || out.Revision < 1) {
			return registry.ErrConflict
		}
		return err
	}
	enteredStopped := b.PowerState == registry.PowerStopped
	var ack protectionReceipt
	var scope workerclient.Execution
	for retry := false; ack.ID == ""; retry = true {
		m, err := current()
		if err != nil {
			return none, nil, err
		}
		ref := WorkerExecution(b)
		st := WorkerLifecycleStatus{Instance: ref.InstanceID, Incarnation: ref.IncarnationID,
			Epoch: ref.Epoch, Revision: ref.Epoch*2 - 1, Power: "RUNNING"}
		if !retry && b.PowerState == registry.PowerRunning && ref.Epoch > 0 {
			_, err = e.ApplyMachinePolicy(ctx, b, control)
		} else {
			st, err = e.ObservePolicy(ctx, b, control)
		}
		if err != nil {
			return none, nil, err
		}
		if entry.Trigger == RawIngressTrigger && st.Power != "RUNNING" && st.Power != "STANDBY" {
			return none, nil, registry.ErrConflict
		}
		if entry.Trigger == RawIngressTrigger && st.Power == "STANDBY" && !st.RawStandbyWake {
			return none, nil, &Failure{Code: "CAPABILITY_NOT_VERIFIED", Message: "the Worker has not advertised raw standby wake"}
		}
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
		if err = reauthorize(); err != nil {
			return none, nil, err
		}
		args := map[string]any{"reason": entry.Trigger, "trigger": entry.Trigger,
			"expected_binding_revision": st.Revision, "authorization_revision": 1, "endpoint_revision": entry.Revision}
		var wakeKind string
		switch st.Power {
		case "HIBERNATED":
			wakeKind = rt.VMRestore
		case "STOPPED":
			wakeKind = rt.Launch
			if !enteredStopped {
				return none, nil, &Failure{Code: "STATE_CONFLICT", Message: "execution stopped while access was pending"}
			}
			if err := e.checkColdWakeBootEnvironment(ctx, b); err != nil {
				return none, nil, err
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
		a, err := e.registerConnection(ctx, b, id, protectionPrincipal, scope, wakeKind)
		if errors.Is(err, registry.ErrGeneration) {
			// The other access may have projected the same restore first.
			// Recheck the original binding and admit against its latest epoch.
			continue
		}
		if err != nil {
			return none, nil, err
		}
		if release == nil {
			release = e.connectionRelease(a, client)
		}
		if err := call("RequestWake", id+"-admit", scope, args, &ack); err != nil {
			var fault *workerclient.Fault
			if errors.As(err, &fault) && (fault.Code == "E_STALE_EXECUTION" || fault.Code == "E_STALE_REVISION") {
				ack = protectionReceipt{}
				continue
			}
			return none, nil, err
		}
	}

	waiter, _ := client.(rt.OperationWaiter)
	var linkedRevision int64
	for {
		if ack.State == "released" {
			switch ack.Reason {
			case "statepoint_restore_failed":
				return none, nil, &Failure{StatePointWakeFailed, "Worker could not restore the saved execution"}
			case "resource_pressure":
				return none, nil, rt.ErrResourcePressure
			case registry.ReasonOOMPressureEvicted:
				return none, nil, pressureEvictedFailure()
			default:
				return none, nil, auth.ErrForbidden
			}
		}
		if ack.Revision > linkedRevision && (ack.Wake != "" || linkedRevision > 0) {
			if err := e.DB.ObserveAccessWakeDecision(ctx, id, ack.Wake, ack.Revision); err != nil {
				return none, nil, err
			}
			linkedRevision = ack.Revision
		}
		if err := reauthorize(); err != nil {
			return none, nil, err
		}
		if ack.Kind == "hold" && ack.State == "active" {
			execution := workerclient.Execution{InstanceID: ack.Instance, IncarnationID: ack.Incarnation, Epoch: ack.Epoch}
			if ack.Incarnation == "" || ack.Epoch < scope.Epoch {
				return none, nil, registry.ErrConflict
			}
			if _, err := current(); err != nil {
				return none, nil, err
			}
			if WorkerExecution(b) != execution || b.PowerState != registry.PowerRunning {
				st, err := e.ObservePolicy(ctx, b, control)
				if err != nil {
					return none, nil, err
				}
				if st.Execution() != execution || st.Power != "RUNNING" || ack.Wake == "" {
					return none, nil, registry.ErrStaleObservation
				}
				adapter, err := e.ForBinding(b)
				if err != nil {
					return none, nil, err
				}
				if err := e.projectAutoPower(ctx, b, adapter, st, ack.Wake, entry.operationID); err != nil &&
					!errors.Is(err, registry.ErrStaleObservation) {
					return none, nil, err
				}
				if _, err := current(); err != nil {
					return none, nil, err
				}
			}
			if WorkerExecution(b) == execution && b.PowerState == registry.PowerRunning {
				if err := reauthorize(); err != nil {
					return none, nil, err
				}
				accepted = true
				return b, release, nil
			}
		}

		if waiter == nil {
			return none, nil, rt.ErrUnsupported
		}
		_, err := waiter.WaitOperationChange(ctx, rt.OperationChange{OperationID: id, InstanceID: scope.InstanceID, Revision: ack.Revision, Access: &rt.AccessChange{Principal: protectionPrincipal, WakeStage: ack.WakeStage}})
		if err != nil {
			return none, nil, err
		}
		if err := call("QueryProtection", "", scope, map[string]any{}, &ack); err != nil {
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
		if err := verifyStoppedBinding(ctx, control.DiscoverLaunchBinding, b.RuntimeName, rt.LaunchBinding{InstanceID: st.Instance, ExecutionEpoch: st.Epoch}); err != nil {
			return err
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
		current := rt.ExecutionRef{InstanceID: st.Instance, IncarnationID: st.Incarnation, ExecutionEpoch: st.Epoch}
		if st.Instance != b.RuntimeInstanceObjectID {
			return registry.ErrStaleObservation
		}
		inv, err := control.NativeInventory(ctx, current)
		if err != nil {
			return err
		}
		if !validRunningInventory(inv, current, b.RuntimeBundleID) {
			return registry.ErrStaleObservation
		}
		x := runningNativeObservation(b, current, inv)
		if current == b.ExecutionRef() {
			if !inv.ManagedStandby() {
				return registry.ErrStaleObservation
			}
		} else {
			if inv.Execution.LastOperationID != "" {
				operation = inv.Execution.LastOperationID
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
			x.Native.VerifiedLaunch = op.Kind == "launch"
			x.Native.VerifiedRestore = !x.Native.VerifiedLaunch
		}
		keys := e.observeSystemGuest(ctx, b, adapter, &x, 30*time.Second)
		if err := e.DB.ObserveOwnedMachine(ctx, b.ID, owner, x); err != nil || keys == "" {
			return err
		}
		b.IncarnationID, b.ExecutionEpoch = current.IncarnationID, current.ExecutionEpoch
		return e.queueNativeSSH(ctx, b, keys)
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
	if err := verifyStoppedBinding(ctx, control.DiscoverLaunchBinding, b.RuntimeName, rt.LaunchBinding{InstanceID: source.InstanceID, ExecutionEpoch: source.ExecutionEpoch}); err != nil {
		return err
	}
	x := stoppedNativeObservation(b, source)
	x.ExpectedPowerState = b.PowerState
	x.Native.VerifiedStop, x.Native.PressureEvicted = true, true
	x.StateReason = JSON(registry.ReasonOOMPressureEvicted)
	return e.DB.ObserveOwnedMachine(ctx, b.ID, owner, x)
}
