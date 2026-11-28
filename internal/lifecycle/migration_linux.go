package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

const (
	migrationSourceHeld     = "source_held"
	migrationGuestRebind    = "guest_rebind"
	migrationNetworkReady   = "network_ready"
	migrationNetworkFence   = "network_fence"
	migrationNetworkDrain   = "network_withdrawal"
	migrationNetworkPublish = "network_publish"
)

type migrationPairer interface {
	MigrationPair(rt.Adapter) rt.MigrationControl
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
	// Replay remote steps against the original Worker pair. Source and target
	// adapters are resolved by the ticket even after the current owner changes.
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
		if err := d.checkColdBootEnvironment(ctx); err != nil {
			return d.fail(ctx, err)
		}
		if err := d.worker(ctx, rt.MigrationPreflightTarget); err != nil {
			return d.fail(ctx, err)
		}
		d.record.Evidence.SourceMayBeHeld = true
		d.record.Evidence.HoldStarted = time.Now().UnixMilli()
		return d.save(ctx, rt.MigrationHoldSource)
	case rt.MigrationHoldSource:
		if err := d.worker(ctx, rt.MigrationHoldSource); err != nil {
			return d.fail(ctx, err)
		}
		hold := d.record.Evidence.Receipts[rt.MigrationHoldSource]
		if hold.ManifestDigest == "" || d.record.Ticket.Mode == rt.MigrationLive && hold.CaptureID == "" {
			return d.fail(ctx, rt.ErrUncertain)
		}
		return d.save(ctx, migrationSourceHeld)
	case migrationSourceHeld:
		d.record.Evidence.TargetMayExist = true
		return d.save(ctx, rt.MigrationPrepareTarget)
	case rt.MigrationPrepareTarget:
		if err := d.worker(ctx, rt.MigrationPrepareTarget); err != nil {
			return d.fail(ctx, err)
		}
		if d.record.Evidence.Network != nil {
			return d.save(ctx, migrationNetworkReady)
		}
		return d.save(ctx, rt.MigrationFenceSource)
	case migrationNetworkReady, migrationNetworkFence, migrationNetworkDrain, migrationNetworkPublish:
		return d.advanceNetwork(ctx)
	case rt.MigrationFenceSource:
		if err := d.worker(ctx, rt.MigrationFenceSource); err != nil {
			return d.fail(ctx, err)
		}
		if d.record.Evidence.Network != nil {
			return d.save(ctx, migrationNetworkDrain)
		}
		return d.save(ctx, registry.MigrationSourceFenced)
	case registry.MigrationSourceFenced:
		if err := d.checkColdBootEnvironment(ctx); err != nil {
			return d.fail(ctx, err)
		}
		_, err := d.engine.DB.CommitMachineMigration(ctx, d.op)
		if err != nil {
			return d.fail(ctx, err)
		}
		return nil
	case registry.MigrationCommitted:
		next := registry.MigrationActivating
		if d.record.Evidence.Network != nil {
			next = migrationNetworkPublish
		}
		return d.save(ctx, next)
	case registry.MigrationActivating:
		if err := d.worker(ctx, rt.MigrationActivateTarget); err != nil {
			return d.fail(ctx, err)
		}
		d.record.Evidence.ActivatedAt = time.Now().UnixMilli()
		next := migrationGuestRebind
		if d.record.Evidence.Network != nil {
			next = migrationNetworkPublish
		}
		_, err := d.engine.DB.RecordMigrationActivation(ctx, d.op, next, d.record.Evidence)
		return err
	case migrationGuestRebind:
		if err := d.verifyFreshGuest(ctx); err != nil {
			return d.fail(ctx, err)
		}
		return d.save(ctx, rt.MigrationFinalizeTarget)
	case rt.MigrationFinalizeTarget:
		return d.run(ctx, rt.MigrationFinalizeSource)
	case rt.MigrationFinalizeSource:
		if err := d.worker(ctx, rt.MigrationFinalizeSource); err != nil {
			return d.fail(ctx, err)
		}
		_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, registry.MigrationCompleted, d.record.Evidence, registry.Succeeded, nil)
		return err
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

func (d *migrationDriver) run(ctx context.Context, next string) error {
	if err := d.worker(ctx, d.record.Phase); err != nil {
		return d.fail(ctx, err)
	}
	return d.save(ctx, next)
}

func (d *migrationDriver) worker(ctx context.Context, step string) error {
	m := d.record
	request := rt.MigrationStepRequest{Ticket: m.Ticket, Step: step, Decision: m.OwnerDecision(), Network: m.Evidence.Network}
	request.Hold = migrationPrior(m, rt.MigrationHoldSource)
	if step == rt.MigrationPreflightTarget || step == rt.MigrationHoldSource {
		request.Hold = migrationPrior(m, rt.MigrationInspectSource)
	}
	request.Ready = migrationPrior(m, rt.MigrationPrepareTarget)
	request.Fence = migrationPrior(m, rt.MigrationFenceSource)
	request.Abort = migrationPrior(m, rt.MigrationAbortTarget)
	control := d.pair
	if control == nil {
		endpoint := d.source
		if request.Endpoint().WorkerID == m.Ticket.Target.WorkerID {
			endpoint = d.target
		}
		control = endpoint.(rt.MigrationControl)
	}
	out, err := control.MigrationStep(ctx, request)
	if err != nil {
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
	if errors.As(cause, &fault) && fault.Code == "E_OPERATION_IN_PROGRESS" {
		// The Worker has the original stage. Its durable step will be
		// observed again by the regular lifecycle scheduler.
		return nil
	}
	var code = "MIGRATION_STEP_FAILED"
	var detail *rt.Error
	switch {
	case errors.As(cause, &detail) && detail.Code != "":
		code = detail.Code
	case errors.Is(cause, rt.ErrUnsupported):
		code = "NOT_SUPPORTED"
	case errors.Is(cause, rt.ErrUnavailable):
		code = "RUNTIME_UNAVAILABLE"
	}
	failure := JSON(map[string]string{"code": code, "message": cause.Error()})
	m := d.record
	if m.Decision != "target" && !m.Evidence.SourceMayBeHeld && !m.Evidence.TargetMayExist {
		_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, registry.MigrationAborted, m.Evidence, registry.Failed, failure)
		return err
	}
	definite := !errors.Is(cause, rt.ErrUncertain) &&
		(errors.Is(cause, rt.ErrUnsupported) || errors.Is(cause, rt.ErrInvalid) || errors.Is(cause, registry.ErrConflict))
	if m.Decision == "pending" && m.Phase != registry.MigrationAborting && definite {
		_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, registry.MigrationAborting, m.Evidence, registry.Observing, failure)
		return err
	}
	_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, m.Phase, m.Evidence, registry.RecoveryRequired, failure)
	return err
}

func (d *migrationDriver) abort(ctx context.Context) error {
	if d.record.Evidence.Network != nil {
		if progressed, err := d.abortNetworkTarget(ctx); err != nil {
			return d.fail(ctx, err)
		} else if progressed {
			return nil
		}
	}
	if migrationPrior(d.record, rt.MigrationAbortTarget) == nil {
		// An absent target still returns a durable tombstone preventing a
		// delayed prepare from ever acquiring target writer rights.
		if err := d.worker(ctx, rt.MigrationAbortTarget); err != nil {
			return d.fail(ctx, err)
		}
		return d.save(ctx, registry.MigrationAborting)
	}
	if d.record.Evidence.SourceMayBeHeld && migrationPrior(d.record, rt.MigrationResumeSource) == nil {
		if err := d.worker(ctx, rt.MigrationResumeSource); err != nil {
			return d.fail(ctx, err)
		}
		return d.save(ctx, registry.MigrationAborting)
	}
	if d.record.Evidence.Network != nil {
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
	_, err := d.engine.DB.UpdateMachineMigration(ctx, d.op, registry.MigrationAborted, d.record.Evidence, state, fault)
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

func (d *migrationDriver) checkColdBootEnvironment(ctx context.Context) error {
	if d.record.Ticket.Mode != rt.MigrationCold {
		return nil
	}
	view, err := environment.New(d.engine.DB, d.engine.Config.StateDir).Machine(ctx, d.record.Ticket.MachineID)
	if err != nil || len(view.Effective) == 0 {
		return err
	}
	return &rt.Error{Code: "BOOT_ENVIRONMENT_MIGRATION_UNAVAILABLE",
		Message: "The target cold migration path cannot apply the configured boot environment", Cause: rt.ErrUnsupported}
}

func (d *migrationDriver) inspectNetwork(ctx context.Context) error {
	reader, ok := d.source.(migrationAttachmentReader)
	if !ok {
		if local, ok := d.source.(interface{ WorkerSocket() string }); ok && local.WorkerSocket() != "" {
			reader = wc.Client{Socket: local.WorkerSocket(), Bundle: d.record.Ticket.Source.BundleDigest}
		} else {
			return &rt.Error{Code: "NOT_SUPPORTED", Message: "source route cannot attest to its network attachment"}
		}
	}
	m := d.record
	var a wc.NetworkAttachment
	var err error
	if m.Evidence.SourcePower == registry.PowerRunning {
		a, err = reader.LookupAttachment(ctx, WorkerExecution(migrationBinding(m.Ticket.Source)))
	}
	var fault *wc.Fault
	noAttachment := errors.Is(err, rt.ErrNotFound) || errors.As(err, &fault) && fault.Code == "E_NOT_FOUND"
	if m.Evidence.SourcePower != registry.PowerRunning || noAttachment {
		var spec struct {
			Network *rt.LaunchNetwork `json:"network"`
		}
		machine, loadErr := d.engine.DB.GetMachine(ctx, m.Ticket.MachineID)
		if loadErr != nil {
			return loadErr
		}
		if loadErr = json.Unmarshal(machine.Spec, &spec); loadErr != nil {
			return loadErr
		}
		if spec.Network != nil {
			return &rt.Error{Code: "NOT_SUPPORTED", Message: "configured private attachment is unavailable for an exact transfer"}
		}
		d.record.Evidence.Connection = "isolated"
		return nil
	}
	if err != nil {
		return err
	}
	return d.seedMigrationNetwork(ctx, a)
}
