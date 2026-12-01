package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

const (
	migrationGuestRebind    = "guest_rebind"
	migrationNetworkPublish = "network_publish"
)

type migrationPairer interface {
	MigrationPair(rt.Adapter) rt.MigrationControl
}

type migrationPrecopier interface {
	CanPrecopyMigration() bool
	PrecopyMigration(context.Context, rt.MigrationTicket, *rt.MigrationReceipt) (json.RawMessage, error)
	AbortPrecopy(context.Context, rt.MigrationTicket, *rt.MigrationReceipt)
}

type migrationSourceCleanup interface {
	FinalizeMigrationSource(context.Context, rt.MigrationStepRequest) (rt.MigrationReceipt, error)
	ReleaseMigrationBackup(context.Context, rt.MigrationTicket) error
}

type migrationAttachmentReader interface {
	LookupAttachment(context.Context, wc.Execution) (wc.NetworkAttachment, error)
}

func migrationBinding(endpoint rt.MigrationEndpoint) registry.Binding {
	return registry.Binding{WorkerID: endpoint.WorkerID, RuntimeInstanceID: endpoint.RuntimeInstanceID,
		LocalInstanceID: endpoint.LocalInstanceID, RuntimeBundleID: endpoint.BundleID, RuntimeName: endpoint.RuntimeName,
		ID: endpoint.BindingID, Generation: endpoint.Generation, RuntimeInstanceObjectID: endpoint.Execution.InstanceID,
		IncarnationID: endpoint.Execution.IncarnationID, ExecutionEpoch: endpoint.Execution.ExecutionEpoch}
}

func (e *Engine) AdmitMigrationRoute(route rt.BundleRoute, _ string) error {
	adapter, err := e.ForBinding(registry.Binding{WorkerID: route.Owner(), RuntimeInstanceID: route.InstanceID,
		LocalInstanceID: route.LocalID(), RuntimeBundleID: route.BundleID})
	if err != nil {
		return err
	}
	if _, paired := adapter.(migrationPairer); paired {
		return nil
	}
	if _, single := adapter.(rt.MigrationControl); single {
		return nil
	}
	return &rt.Error{Code: "NOT_SUPPORTED", Message: "source route does not support cross-Worker migration"}
}

type migrationDriver struct {
	engine *Engine
	op     registry.Operation
	record registry.MachineMigration
	source rt.Adapter
	target rt.Adapter
	pair   rt.MigrationControl
}

func (e *Engine) driveMigration(ctx context.Context, op registry.Operation) error {
	// Successful phases have already committed the receipts needed by their
	// successor. Wait for the scheduler only when the durable record has not
	// advanced, for example while a Worker is still exporting.
	const maxImmediatePhases = 16
	for range maxImmediatePhases {
		if err := e.checkOperationControl(ctx, op); err != nil {
			return err
		}
		if err := e.driveMigrationStep(ctx, op); err != nil {
			return err
		}
		next, err := e.DB.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if next.Version <= op.Version || next.Terminal() || next.State == registry.RecoveryRequired {
			return nil
		}
		// Yield after publishing availability. The reconciler can drive
		// cleanup independently of the target-ready transition.
		if next.Stage == registry.MigrationCleanupPending && op.Stage != next.Stage {
			return nil
		}
		op = next
	}
	return nil
}

func (e *Engine) driveMigrationStep(ctx context.Context, op registry.Operation) error {
	record, err := e.DB.GetMachineMigration(ctx, op.ID)
	if err != nil {
		return err
	}
	d := migrationDriver{engine: e, op: op, record: record}
	if d.record.Evidence.Receipts == nil {
		d.record.Evidence.Receipts = map[string]rt.MigrationReceipt{}
	}
	if op.State == registry.Queued {
		return d.save(ctx, registry.MigrationPreparing)
	}
	if record.Decision == "pending" && record.CancelRequested && record.Phase != registry.MigrationAborting {
		return d.save(ctx, registry.MigrationAborting)
	}
	if record.Phase == registry.MigrationAborting && !record.Evidence.SourceMayBeHeld && !record.Evidence.TargetMayExist {
		return d.finishAbort(ctx)
	}
	// After the decision, all activation and repair use the committed target
	// directly. The retired source is contacted only for final cleanup.
	if record.Decision == "target" {
		endpoint := record.Ticket.Target
		if record.Phase == registry.MigrationCleanupPending {
			if record.Evidence.CleanupRetryAt > time.Now().UnixMilli() {
				return nil
			}
			endpoint = record.Ticket.Source
		}
		adapter, err := e.ForBinding(migrationBinding(endpoint))
		if err != nil {
			return d.fail(ctx, err)
		}
		control, ok := adapter.(rt.MigrationControl)
		if !ok {
			return d.fail(ctx, rt.ErrUnsupported)
		}
		if endpoint == record.Ticket.Target {
			d.target = adapter
		} else {
			d.source = adapter
		}
		d.pair = control
		return d.advance(ctx)
	}

	d.source, err = e.ForBinding(migrationBinding(record.Ticket.Source))
	if err != nil {
		return d.fail(ctx, err)
	}
	d.target, err = e.ForBinding(migrationBinding(record.Ticket.Target))
	if err != nil {
		return d.fail(ctx, err)
	}
	if p, ok := d.source.(migrationPairer); ok {
		d.pair = p.MigrationPair(d.target)
	}
	if d.pair == nil {
		if _, srcOK := d.source.(rt.MigrationControl); !srcOK {
			return d.fail(ctx, rt.ErrUnsupported)
		}
		if _, dstOK := d.target.(rt.MigrationControl); !dstOK {
			return d.fail(ctx, rt.ErrUnsupported)
		}
	}
	return d.advance(ctx)
}

func (d *migrationDriver) advance(ctx context.Context) error {
	switch d.record.Phase {
	case registry.MigrationPreparing:
		return d.save(ctx, rt.MigrationInspectSource)
	case rt.MigrationInspectSource:
		if err := d.worker(ctx, rt.MigrationInspectSource); err != nil {
			return d.fail(ctx, err)
		}
		if err := d.checkVolumeRoutes(ctx); err != nil {
			return d.fail(ctx, err)
		}
		if err := d.inspectNetwork(ctx); err != nil {
			return d.fail(ctx, err)
		}
		return d.save(ctx, rt.MigrationPreflightTarget)
	case rt.MigrationPreflightTarget:
		if frozen, err := d.freezeMigrationBoot(ctx); err != nil {
			return d.fail(ctx, err)
		} else if frozen {
			// Leave the sealed reference to its TTL if the journal write
			// returns an error after the commit outcome becomes uncertain.
			return d.save(ctx, rt.MigrationPreflightTarget)
		}
		if d.record.Ticket.Mode == rt.MigrationLive && !d.record.Evidence.TargetMayExist {
			// Preflight may leave fenced target resources. Register the
			// abort obligation before the first call, even on old Workers.
			d.record.Evidence.TargetMayExist = true
			return d.save(ctx, rt.MigrationPreflightTarget)
		}
		if err := d.worker(ctx, rt.MigrationPreflightTarget); err != nil {
			return d.fail(ctx, err)
		}
		if err := d.checkMigrationBootPreflight(); err != nil {
			return d.fail(ctx, err)
		}
		if d.canPrewarm() {
			d.record.Evidence.TargetMayExist = true
			return d.save(ctx, rt.MigrationPrewarmTarget)
		}
		if d.canPrecopy() {
			d.record.Evidence.TargetMayExist = true
			return d.save(ctx, rt.MigrationPrecopyTarget)
		}
		return d.beginHold(ctx)
	case rt.MigrationPrewarmTarget:
		if err := d.transferToTarget(ctx, rt.MigrationPrewarmTarget); err != nil {
			if errors.Is(err, registry.ErrRevision) {
				return err
			}
			return d.fail(ctx, err)
		}
		if d.canPrecopy() {
			return d.save(ctx, rt.MigrationPrecopyTarget)
		}
		return d.beginHold(ctx)
	case rt.MigrationPrecopyTarget:
		if err := d.precopyToTarget(ctx); err != nil {
			if errors.Is(err, registry.ErrRevision) || ctx.Err() != nil {
				return err
			}
			return d.fail(ctx, err)
		}
		return d.beginHold(ctx)
	case rt.MigrationHoldSource:
		if err := d.worker(ctx, rt.MigrationHoldSource); err != nil {
			return d.fail(ctx, err)
		}
		hold := d.record.Evidence.Receipts[rt.MigrationHoldSource]
		if hold.ManifestDigest == "" || d.record.Ticket.Mode == rt.MigrationLive && hold.CaptureID == "" {
			return d.fail(ctx, rt.ErrUncertain)
		}
		d.record.Evidence.TargetMayExist = true
		return d.save(ctx, rt.MigrationPrepareTarget)
	case rt.MigrationPrepareTarget:
		if err := d.transferToTarget(ctx, rt.MigrationPrepareTarget); err != nil {
			if errors.Is(err, registry.ErrRevision) {
				return err
			}
			return d.fail(ctx, err)
		}
		if d.record.Evidence.Network != nil {
			if err := d.prepareMigrationNetwork(ctx); err != nil {
				return d.fail(ctx, err)
			}
		}
		return d.save(ctx, rt.MigrationFenceSource)
	case rt.MigrationFenceSource:
		if err := d.worker(ctx, rt.MigrationFenceSource); err != nil {
			return d.fail(ctx, err)
		}
		if d.record.Evidence.Network != nil {
			n, err := d.loadNetwork()
			if err != nil {
				return d.fail(ctx, err)
			}
			if err := d.acceptSourceNetworkFence(&n); err != nil {
				delete(d.record.Evidence.Receipts, rt.MigrationFenceSource)
				return d.fail(ctx, err)
			}
			d.saveNetwork(n)
		}
		return d.save(ctx, registry.MigrationSourceFenced)
	case registry.MigrationSourceFenced:
		if d.record.Evidence.Network != nil {
			n, err := d.loadNetwork()
			if err != nil {
				return d.fail(ctx, err)
			}
			if n.OverlayFence != nil && !n.Withdrawn {
				if err := d.withdrawMigrationNetwork(ctx, &n); err != nil {
					return d.fail(ctx, err)
				}
				d.saveNetwork(n)
				return d.save(ctx, registry.MigrationSourceFenced)
			}
		}
		if err := d.checkColdBootEnvironment(ctx); err != nil {
			return d.fail(ctx, err)
		}
		_, err := d.engine.DB.CommitMachineMigration(ctx, d.op)
		if err != nil {
			return d.fail(ctx, err)
		}
		return nil
	case registry.MigrationActivating:
		if err := d.activateMigrationTarget(ctx); err != nil {
			return d.fail(ctx, err)
		}
		d.record.Evidence.ActivatedAt = time.Now().UnixMilli()
		next := migrationGuestRebind
		if d.record.Evidence.Network != nil {
			if err := d.recordMigrationNetworkActivation(); err != nil {
				delete(d.record.Evidence.Receipts, rt.MigrationActivateTarget)
				return d.fail(ctx, err)
			}
			next = migrationNetworkPublish
		} else {
			d.record.Evidence.Milestones.NetworkReady = d.record.Evidence.ActivatedAt
		}
		_, err := d.engine.DB.RecordMigrationActivation(ctx, d.op, next, d.record.Evidence)
		if err == nil {
			d.releaseMigrationBootEnvironment()
		}
		return err
	case migrationNetworkPublish:
		if err := d.publishMigrationNetwork(ctx); err != nil {
			return d.fail(ctx, err)
		}
		return d.save(ctx, migrationGuestRebind)
	case migrationGuestRebind:
		if err := d.verifyFreshGuest(ctx); err != nil {
			return d.fail(ctx, err)
		}
		d.record.Evidence.Milestones.GuestReady = time.Now().UnixMilli()
		return d.save(ctx, rt.MigrationFinalizeTarget)
	case rt.MigrationFinalizeTarget:
		if err := d.worker(ctx, rt.MigrationFinalizeTarget); err != nil {
			return d.fail(ctx, err)
		}
		return d.beginCleanup(ctx)
	case registry.MigrationCleanupPending:
		return d.cleanupSource(ctx)
	case registry.MigrationAborting:
		return d.abort(ctx)
	default:
		return fmt.Errorf("%w: unexpected migration phase %q", registry.ErrOperationState, d.record.Phase)
	}
}

func (d *migrationDriver) save(ctx context.Context, phase string) error {
	_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, phase, d.record.Evidence, registry.Observing, d.op.Error)
	return err
}

func (d *migrationDriver) beginHold(ctx context.Context) error {
	d.record.Evidence.SourceMayBeHeld = true
	d.record.Evidence.HoldStarted = time.Now().UnixMilli()
	return d.save(ctx, rt.MigrationHoldSource)
}

func (d *migrationDriver) canPrewarm() bool {
	root, ok := nodeproto.InspectedTemplateRoot(d.record.Ticket, migrationPrior(d.record, rt.MigrationInspectSource))
	if !ok {
		return false
	}
	control, ok := d.pair.(interface{ CanPrewarmMigration(string) bool })
	if !ok || !control.CanPrewarmMigration(root.ID) {
		return false
	}
	var preflight struct {
		Supported bool `json:"prewarm_template_root_v1"`
	}
	receipt := d.record.Evidence.Receipts[rt.MigrationPreflightTarget]
	return json.Unmarshal(receipt.Details, &preflight) == nil && preflight.Supported
}

func (d *migrationDriver) canPrecopy() bool {
	if _, ok := nodeproto.InspectedPrecopyCap(d.record.Ticket, migrationPrior(d.record, rt.MigrationInspectSource)); !ok {
		return false
	}
	control, ok := d.pair.(migrationPrecopier)
	if !ok || !control.CanPrecopyMigration() {
		return false
	}
	var preflight struct {
		Supported bool `json:"precopy_ram_v1"`
	}
	receipt := d.record.Evidence.Receipts[rt.MigrationPreflightTarget]
	return json.Unmarshal(receipt.Details, &preflight) == nil && preflight.Supported
}

func (d *migrationDriver) precopyToTarget(ctx context.Context) error {
	control, ok := d.pair.(migrationPrecopier)
	if !ok || !control.CanPrecopyMigration() {
		return nil
	}
	inspect := migrationPrior(d.record, rt.MigrationInspectSource)
	stream, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go d.engine.watchOperationRevision(stream, d.op, cancel)
	summary, err := control.PrecopyMigration(stream, d.record.Ticket, inspect)
	if cause := context.Cause(stream); cause != nil {
		control.AbortPrecopy(context.Background(), d.record.Ticket, inspect)
		return cause
	}
	if err != nil {
		control.AbortPrecopy(context.Background(), d.record.Ticket, inspect)
		return err
	}
	d.record.Evidence.Precopy = summary
	return nil
}

func (d *migrationDriver) transferToTarget(ctx context.Context, step string) error {
	stream, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Cancel a long transfer when the durable operation changes. The
	// subsequent drive can then release the target within its normal fence.
	go d.engine.watchOperationRevision(stream, d.op, cancel)
	err := d.worker(stream, step)
	if cause := context.Cause(stream); cause != nil {
		return cause
	}
	return err
}

func (d *migrationDriver) beginCleanup(ctx context.Context) error {
	d.record.Evidence.Milestones.CleanupPending = time.Now().UnixMilli()
	return d.save(ctx, registry.MigrationCleanupPending)
}

func (d *migrationDriver) cleanupSource(ctx context.Context) error {
	evidence := &d.record.Evidence
	cleanup, split := d.source.(migrationSourceCleanup)
	if evidence.Milestones.SourceFinalized == 0 {
		if err := d.worker(ctx, rt.MigrationFinalizeSource); err != nil {
			return d.fail(ctx, err)
		}
		evidence.Milestones.SourceFinalized = time.Now().UnixMilli()
		if !split {
			// The legacy control call combines Worker finalization and
			// successful backup release in a single receipt.
			evidence.Milestones.BackupReleased = evidence.Milestones.SourceFinalized
		}
		if split {
			evidence.CleanupError, evidence.CleanupRetryAt, evidence.CleanupAttempts = nil, 0, 0
			return d.save(ctx, registry.MigrationCleanupPending)
		}
	}
	if evidence.Milestones.BackupReleased == 0 {
		if !split {
			return d.fail(ctx, rt.ErrUnsupported)
		}
		if err := cleanup.ReleaseMigrationBackup(ctx, d.record.Ticket); err != nil {
			return d.fail(ctx, err)
		}
		evidence.Milestones.BackupReleased = time.Now().UnixMilli()
	}
	evidence.Milestones.Completed = time.Now().UnixMilli()
	evidence.CleanupError, evidence.CleanupRetryAt, evidence.CleanupAttempts = nil, 0, 0
	_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, registry.MigrationCompleted, *evidence, registry.Succeeded, nil)
	return err
}

func (d *migrationDriver) worker(ctx context.Context, step string) error {
	m := d.record
	request := rt.MigrationStepRequest{Ticket: m.Ticket, Step: step, Decision: m.OwnerDecision(), Network: m.Evidence.Network}
	if boot := m.Evidence.BootEnvironment; boot != nil {
		switch step {
		case rt.MigrationPreflightTarget, rt.MigrationPrepareTarget, rt.MigrationActivateTarget:
			request.BootEnvironment = &boot.BootEnvironmentAttempt
		}
	}
	request.Hold = migrationPrior(m, rt.MigrationHoldSource)
	if step == rt.MigrationPreflightTarget || step == rt.MigrationPrewarmTarget || step == rt.MigrationHoldSource {
		request.Hold = migrationPrior(m, rt.MigrationInspectSource)
	}
	request.Ready = migrationPrior(m, rt.MigrationPrepareTarget)
	request.Fence = migrationPrior(m, rt.MigrationFenceSource)
	request.Abort = migrationPrior(m, rt.MigrationAbortTarget)
	endpoint := d.source
	if request.Endpoint().WorkerID == m.Ticket.Target.WorkerID {
		endpoint = d.target
	}
	control := d.pair
	if control == nil {
		control = endpoint.(rt.MigrationControl)
	}
	execute := control.MigrationStep
	if cleanup, ok := endpoint.(migrationSourceCleanup); ok && step == rt.MigrationFinalizeSource {
		execute = cleanup.FinalizeMigrationSource
	}
	out, err := execute(ctx, request)
	if err != nil {
		var fault *wc.Fault
		if errors.As(err, &fault) && fault.Code == "E_OPERATION_IN_PROGRESS" && fault.OperationChange != nil &&
			fault.OperationChange.InstanceID == request.Endpoint().Execution.InstanceID && fault.OperationChange.MigrationCursor != "" {
			noteOperationWait(ctx, d.op, endpoint, *fault.OperationChange)
		}
		return err
	}
	if !request.Matches(out) {
		return rt.ErrUncertain
	}
	d.record.Evidence.Receipts[step] = out
	return nil
}

func migrationPrior(m registry.MachineMigration, step string) *rt.MigrationReceipt {
	if proof, ok := m.Evidence.Receipts[step]; ok {
		return &proof
	}
	return nil
}

func (d *migrationDriver) fail(ctx context.Context, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var fault *wc.Fault
	bulkBusy := d.record.Phase == rt.MigrationPrewarmTarget && nodeproto.FailureCode(cause) == nodeproto.CodeBusy
	if bulkBusy || errors.As(cause, &fault) && fault.Code == "E_OPERATION_IN_PROGRESS" {
		// The Worker has the original stage. Its durable step will be
		// observed again by the regular lifecycle scheduler.
		return nil
	}
	var code = "MIGRATION_STEP_FAILED"
	var detail *rt.Error
	var bootFailure *Failure
	switch {
	case errors.Is(cause, rt.ErrResourcePressure):
		code = "RESOURCE_PRESSURE"
	case errors.As(cause, &detail) && detail.Code != "":
		code = detail.Code
	case errors.As(cause, &bootFailure):
		code = bootFailure.Code
	case errors.Is(cause, rt.ErrUnsupported):
		code = "NOT_SUPPORTED"
	case errors.Is(cause, rt.ErrUnavailable):
		code = "RUNTIME_UNAVAILABLE"
	}
	failure := JSON(map[string]string{"code": code, "message": cause.Error()})
	if d.record.Phase == registry.MigrationCleanupPending {
		evidence := &d.record.Evidence
		evidence.CleanupAttempts = min(evidence.CleanupAttempts+1, 7)
		delay := min(time.Duration(1<<(evidence.CleanupAttempts-1))*time.Second, time.Minute)
		evidence.CleanupRetryAt = time.Now().Add(delay).UnixMilli()
		evidence.CleanupError = failure
		return d.save(ctx, registry.MigrationCleanupPending)
	}
	m := d.record
	if m.Decision != "target" && !m.Evidence.SourceMayBeHeld && !m.Evidence.TargetMayExist {
		_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, registry.MigrationAborted, m.Evidence, registry.Failed, failure)
		if err == nil {
			d.releaseMigrationBootEnvironment()
		}
		return err
	}
	definite := !errors.Is(cause, rt.ErrUncertain) &&
		(errors.Is(cause, rt.ErrUnsupported) || errors.Is(cause, rt.ErrInvalid) || errors.Is(cause, registry.ErrConflict))
	if fault != nil && fault.Code == "E_MIGRATION_COLD_SOURCE_EXITED" {
		definite = true
	}
	if m.Ticket.Mode == rt.MigrationCold && m.Evidence.SourcePower == registry.PowerRunning &&
		errors.Is(cause, rt.ErrUnavailable) && migrationPrior(m, rt.MigrationHoldSource) != nil &&
		(m.Phase == rt.MigrationPrepareTarget || m.Phase == rt.MigrationFenceSource) {
		// A transport break can be the first sign of a stopped source.
		// Abort must still obtain the exact target tombstone and re-prove the source.
		definite = true
	}
	if m.Phase == rt.MigrationPrewarmTarget || m.Phase == rt.MigrationPreflightTarget {
		definite = definite || errors.Is(cause, rt.ErrConflict) || errors.Is(cause, rt.ErrResourcePressure)
		if fault != nil {
			switch fault.Code {
			case "E_RESOURCE_LIMIT", "E_RESOURCE_PRESSURE", "E_IDEMPOTENCY_CONFLICT", "E_FENCE_UNPROVEN":
				definite = true
			}
		}
	}
	if m.Decision == "pending" && m.Phase != registry.MigrationAborting && definite {
		_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, registry.MigrationAborting, m.Evidence, registry.Observing, failure)
		return err
	}
	_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, m.Phase, m.Evidence, registry.RecoveryRequired, failure)
	return err
}

func (d *migrationDriver) abort(ctx context.Context) error {
	if control, ok := d.pair.(migrationPrecopier); ok && d.record.Ticket.Mode == rt.MigrationLive &&
		(len(d.record.Evidence.Precopy) > 0 || d.canPrecopy()) {
		control.AbortPrecopy(ctx, d.record.Ticket, migrationPrior(d.record, rt.MigrationInspectSource))
	}
	if migrationPrior(d.record, rt.MigrationAbortTarget) == nil {
		// An absent target still returns a durable tombstone preventing a
		// delayed prepare from ever acquiring target writer rights.
		if err := d.worker(ctx, rt.MigrationAbortTarget); err != nil {
			return d.fail(ctx, err)
		}
		if d.record.Evidence.Network != nil {
			if err := d.acceptNetworkTargetAbort(); err != nil {
				delete(d.record.Evidence.Receipts, rt.MigrationAbortTarget)
				return d.fail(ctx, err)
			}
		}
		return d.save(ctx, registry.MigrationAborting)
	}
	if d.record.Evidence.Network != nil {
		n, err := d.loadNetwork()
		if err != nil {
			return d.fail(ctx, err)
		}
		if n.OverlayFence != nil && !n.Withdrawn {
			if err := d.withdrawMigrationNetwork(ctx, &n); err != nil {
				return d.fail(ctx, err)
			}
			d.saveNetwork(n)
			return d.save(ctx, registry.MigrationAborting)
		}
	}
	if d.record.Evidence.SourceMayBeHeld && migrationPrior(d.record, rt.MigrationResumeSource) == nil {
		if err := d.engine.DB.CheckMigrationSourceOwner(ctx, d.record.Ticket, d.record.Evidence.SourcePower); err != nil {
			return d.fail(ctx, err)
		}
		if err := d.worker(ctx, rt.MigrationResumeSource); err != nil {
			return d.fail(ctx, err)
		}
		return d.save(ctx, registry.MigrationAborting)
	}
	if d.record.Evidence.SourceMayBeHeld && d.record.Evidence.Network != nil &&
		d.record.Evidence.Receipts[rt.MigrationResumeSource].StoppedSource() == nil {
		if err := d.restoreAbortedNetwork(ctx); err != nil {
			return d.fail(ctx, err)
		}
	}
	return d.finishAbort(ctx)
}

func (d *migrationDriver) finishAbort(ctx context.Context) error {
	state, fault := registry.Failed, d.op.Error
	if d.record.CancelRequested {
		state, fault = registry.Cancelled, nil
	}
	if d.record.Evidence.Receipts[rt.MigrationResumeSource].StoppedSource() != nil {
		state = registry.Failed
		fault = JSON(map[string]string{"code": "MIGRATION_COLD_SOURCE_EXITED",
			"message": "The exact source stopped before the owner decision", "retry": "after_precondition"})
	}
	_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, registry.MigrationAborted, d.record.Evidence, state, fault)
	if err == nil {
		d.releaseMigrationBootEnvironment()
	}
	return err
}

func (d *migrationDriver) verifyFreshGuest(ctx context.Context) error {
	// M01 credential admission uses the current binding (including incarnation,
	// execution epoch, generation, and Worker). The old source binding is now
	// retired. Probe the new execution before completing a managed migration.
	machine, err := d.engine.DB.GetMachine(ctx, d.record.Ticket.MachineID)
	if err != nil {
		return err
	}
	if machine.CurrentBinding == nil || machine.CurrentBinding.ID != d.record.Ticket.Target.BindingID ||
		machine.CurrentBinding.ExecutionRef() != d.record.Ticket.Target.Execution {
		return registry.ErrGeneration
	}
	template, err := d.engine.DB.GetTemplate(ctx, machine.TemplateID)
	if err != nil || template.GuestRelease == "" {
		return err
	}
	if guest, ok := d.target.(rt.NativeGuestControl); ok {
		return guest.GuestPing(ctx, d.record.Ticket.Target.Execution)
	}
	return rt.ErrUnsupported
}

func (d *migrationDriver) checkVolumeRoutes(ctx context.Context) error {
	return d.engine.DB.CheckMigrationVolumeInspection(ctx, d.op.ID, d.record.Evidence.Receipts[rt.MigrationInspectSource])
}
