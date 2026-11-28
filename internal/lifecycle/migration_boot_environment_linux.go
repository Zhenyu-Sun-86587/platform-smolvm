package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/sealed"
)

func migrationBootUnavailable() error {
	return &rt.Error{Code: "BOOT_ENVIRONMENT_MIGRATION_UNAVAILABLE",
		Message: "The target cold migration path cannot apply the configured boot environment", Cause: rt.ErrUnsupported}
}

func (d *migrationDriver) freezeMigrationBoot(ctx context.Context) (bool, error) {
	evidence := &d.record.Evidence
	ticket := d.record.Ticket
	if ticket.Mode != rt.MigrationCold || evidence.BootRevision != nil {
		return false, nil
	}
	store := environment.New(d.engine.DB, d.engine.Config.StateDir)
	resolved, err := store.Resolve(ctx, ticket.MachineID, nil)
	if err != nil {
		return false, bootEnvironmentFailure(err)
	}
	defer clear(resolved.Values)
	if len(resolved.Values) != 0 {
		delivery, ok := d.target.(rt.MigrationBootEnvironmentLauncher)
		if !ok {
			return false, migrationBootUnavailable()
		}
		if err := delivery.CheckMigrationBootEnvironment(ctx, ticket); err != nil {
			var unsupported *rt.CapabilityError
			if errors.Is(err, rt.ErrUnsupported) || errors.As(err, &unsupported) {
				return false, migrationBootUnavailable()
			}
			return false, err
		}
		slot := ticket.BootDelivery()
		evidence.BootEnvironment, err = sealBootEnvironment(store.Secrets, slot.OperationID, slot.Expected, resolved)
		if err != nil {
			return false, err
		}
	}
	revision := rt.EnvironmentRevision(resolved.Revision)
	evidence.BootRevision = &revision
	return true, nil
}

func (d *migrationDriver) checkMigrationBootPreflight() error {
	if d.record.Evidence.BootEnvironment == nil {
		return nil
	}
	var details struct {
		Supported bool `json:"boot_environment_migration"`
	}
	if json.Unmarshal(d.record.Evidence.Receipts[rt.MigrationPreflightTarget].Details, &details) != nil || !details.Supported {
		return migrationBootUnavailable()
	}
	return nil
}

func (d *migrationDriver) checkColdBootEnvironment(ctx context.Context) error {
	if d.record.Ticket.Mode != rt.MigrationCold {
		return nil
	}
	evidence := d.record.Evidence
	view, err := environment.New(d.engine.DB, d.engine.Config.StateDir).Machine(ctx, d.record.Ticket.MachineID)
	if err != nil {
		return err
	}
	if evidence.BootRevision == nil && len(view.Effective) == 0 {
		// Older in-flight migrations froze no delivered values.
		return nil
	}
	if evidence.BootRevision == nil || evidence.BootEnvironment == nil && len(view.Effective) != 0 {
		return migrationBootUnavailable()
	}
	if *evidence.BootRevision != rt.EnvironmentRevision(view.Revision) {
		return &rt.Error{Code: "BOOT_ENVIRONMENT_MIGRATION_CHANGED",
			Message: "The boot environment changed before the owner decision", Cause: registry.ErrConflict}
	}
	if attempt := evidence.BootEnvironment; attempt != nil && time.Now().UnixMilli() >= attempt.ExpiresMS {
		return &rt.Error{Code: "BOOT_ENVIRONMENT_EXPIRED", Message: bootEnvironmentMissing().Message, Cause: registry.ErrConflict}
	}
	return nil
}

func (d *migrationDriver) activateMigrationTarget(ctx context.Context) error {
	err := d.worker(ctx, rt.MigrationActivateTarget)
	intent := d.record.Evidence.BootEnvironment
	if intent == nil {
		return err
	}
	if err == nil {
		var details struct {
			Boot *rt.BootEnvironmentProof `json:"boot_environment"`
		}
		if json.Unmarshal(d.record.Evidence.Receipts[rt.MigrationActivateTarget].Details, &details) != nil ||
			details.Boot == nil || details.Boot.Revision != intent.Revision || details.Boot.Execution != d.record.Ticket.Target.Execution {
			delete(d.record.Evidence.Receipts, rt.MigrationActivateTarget)
			return rt.ErrUncertain
		}
		d.record.Evidence.BootApplied = details.Boot
		return nil
	}
	var fault *wc.Fault
	if !errors.As(err, &fault) || fault.Code != "E_OPERATION_IN_PROGRESS" {
		return err
	}
	delivery, ok := d.target.(rt.MigrationBootEnvironmentLauncher)
	if !ok {
		return migrationBootUnavailable()
	}
	ticket := d.record.Ticket
	slot := ticket.BootDelivery()
	data, err := openBootEnvironment(sealed.New(d.engine.Config.StateDir), slot.OperationID, slot.Expected, intent)
	if err != nil {
		return err
	}
	defer clear(data.Values)
	receipt, err := delivery.SubmitMigrationBootEnvironment(ctx, ticket, intent.BootEnvironmentAttempt, data.Nonce, data.Values)
	if err != nil {
		return err
	}
	if !slot.Matches(ticket, receipt, intent.BootEnvironmentAttempt) {
		return rt.ErrUncertain
	}
	return fault
}

func (d *migrationDriver) releaseMigrationBootEnvironment() {
	if intent := d.record.Evidence.BootEnvironment; intent != nil {
		if err := sealed.New(d.engine.Config.StateDir).RemoveBootEnvironment(intent.Material); err != nil {
			slog.Warn("Could not release sealed boot environment material", "operation_id", d.op.ID)
		}
	}
}
