package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	rt "sandbox-platform/internal/runtime"
)

type migrationProductVolume struct {
	ID                 string `json:"volume_id"`
	OwnerID            string `json:"owner_id"`
	AttachmentID       string `json:"attachment_id"`
	DeviceKey          string `json:"device_key"`
	ForkPolicy         string `json:"fork_policy"`
	Revision           int64  `json:"revision"`
	AttachmentRevision int64  `json:"attachment_revision"`
	CapacityBytes      int64  `json:"capacity_bytes"`
}

func unsupportedMigrationVolume() error {
	return &rt.Error{Code: "NOT_SUPPORTED", Message: "migration requires exclusive persistent writable volumes with included data and no active volume snapshots"}
}

func seedMigrationVolumes(ctx context.Context, tx *sql.Tx, ticket rt.MigrationTicket) error {
	rows, err := tx.QueryContext(ctx, `SELECT a.id,a.binding_id,v.id,v.owner_id,v.revision,v.worker_receipt_json,
		v.runtime_instance_id,v.runtime_bundle_id,v.state,
		EXISTS(SELECT 1 FROM volume_attachments other WHERE other.volume_id=v.id AND other.id<>a.id AND other.state='reserved'),
		EXISTS(SELECT 1 FROM volume_snapshots point WHERE point.volume_id=v.id AND point.state='available'),
		EXISTS(SELECT 1 FROM operations o WHERE o.kind='volume' AND json_extract(o.request_json,'$.volume_id')=v.id
			AND o.state IN ('queued','dispatching','observing','recovery_required'))
		FROM volume_attachments a JOIN volumes v ON v.id=a.volume_id
		WHERE a.machine_id=? AND a.state='reserved' ORDER BY v.id`, ticket.MachineID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var selected []migrationProductVolume
	for rows.Next() {
		var item migrationProductVolume
		var binding, raw, instance, bundle, state string
		var shared, snapshot, busy bool
		if err := rows.Scan(&item.AttachmentID, &binding, &item.ID, &item.OwnerID, &item.Revision, &raw,
			&instance, &bundle, &state, &shared, &snapshot, &busy); err != nil {
			return err
		}
		if busy {
			return fmt.Errorf("%w: a volume mutation is still active", ErrConflict)
		}
		if binding != ticket.Source.BindingID || instance != ticket.Source.RuntimeInstanceID ||
			bundle != ticket.Source.BundleID || state != "available" || shared || snapshot {
			return unsupportedMigrationVolume()
		}
		var projected rt.VolumeObservation
		if err := json.Unmarshal([]byte(raw), &projected); err != nil {
			return err
		}
		if projected.ID != item.ID || projected.OwnerID != item.OwnerID || projected.Revision != item.Revision ||
			projected.BundleDigest != ticket.Source.BundleDigest || projected.Lifecycle != "persistent" ||
			projected.CapacityBytes <= 0 || len(projected.Attachments) != 1 || len(projected.Snapshots) != 0 {
			return unsupportedMigrationVolume()
		}
		attachment := projected.Attachments[0]
		if attachment.ID != item.AttachmentID || attachment.InstanceID != ticket.Source.Execution.InstanceID ||
			attachment.Mode != "rw" || attachment.CapturePolicy != "include" {
			return unsupportedMigrationVolume()
		}
		item.DeviceKey, item.ForkPolicy = attachment.DeviceKey, attachment.ForkPolicy
		item.AttachmentRevision, item.CapacityBytes = attachment.Revision, projected.CapacityBytes
		selected = append(selected, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range selected {
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO machine_migration_volumes(operation_id,volume_id,attachment_id,selection_json)
			VALUES(?,?,?,?)`, ticket.ID, item.ID, item.AttachmentID, string(raw)); err != nil {
			return err
		}
	}
	return nil
}

func migrationVolumes(ctx context.Context, db queryer, operation string) ([]migrationProductVolume, error) {
	return queryRows(ctx, db, `SELECT selection_json FROM machine_migration_volumes WHERE operation_id=? ORDER BY volume_id`,
		func(row scanner) (migrationProductVolume, error) {
			var item migrationProductVolume
			var raw string
			if err := row.Scan(&raw); err != nil {
				return item, err
			}
			return item, json.Unmarshal([]byte(raw), &item)
		}, operation)
}

func migrationSourceVolumes(selected []migrationProductVolume, details json.RawMessage) error {
	var held struct {
		Volumes []migrationProductVolume `json:"product_volumes"`
	}
	if len(details) > 0 {
		if err := json.Unmarshal(details, &held); err != nil {
			return err
		}
	}
	if len(held.Volumes) != len(selected) {
		return fmt.Errorf("%w: source Worker product volumes differ from the platform selection", ErrConflict)
	}
	for i, volume := range held.Volumes {
		expected := selected[i]
		if volume.Revision < expected.Revision {
			return ErrRevision
		}
		volume.Revision = expected.Revision
		if volume != expected {
			return fmt.Errorf("%w: source Worker product volume or attachment changed", ErrConflict)
		}
	}
	return nil
}

func (s *Store) CheckMigrationVolumeInspection(ctx context.Context, operation string, receipt rt.MigrationReceipt) error {
	selected, err := migrationVolumes(ctx, s.reader, operation)
	if err != nil {
		return err
	}
	return migrationSourceVolumes(selected, receipt.Details)
}

func targetMigrationVolumes(selected []migrationProductVolume, m MachineMigration,
	receipt rt.MigrationReceipt, active bool) ([]rt.VolumeObservation, error) {
	var observed struct {
		Volumes []rt.VolumeObservation `json:"product_volumes"`
	}
	if len(receipt.Details) > 0 {
		if err := json.Unmarshal(receipt.Details, &observed); err != nil {
			return nil, err
		}
	}
	if len(observed.Volumes) != len(selected) {
		return nil, fmt.Errorf("%w: target Worker product volumes differ from the platform selection", ErrConflict)
	}
	for i := range observed.Volumes {
		volume := &observed.Volumes[i]
		expected := selected[i]
		if volume.Schema != "Volume/1" || volume.ID != expected.ID || volume.OwnerID != expected.OwnerID ||
			volume.BundleDigest != m.Ticket.Target.BundleDigest || volume.RouteID != "deep" ||
			volume.Revision <= expected.Revision || volume.Lifecycle != "persistent" || volume.State != "available" ||
			volume.MachineInstanceID != "" || len(volume.Snapshots) != 0 || len(volume.Attachments) != 1 {
			return nil, fmt.Errorf("%w: target Worker did not reserve the exact product volume", ErrConflict)
		}
		attachment := volume.Attachments[0]
		if attachment.ID != expected.AttachmentID || attachment.InstanceID != m.Ticket.Target.Execution.InstanceID ||
			attachment.DeviceKey != expected.DeviceKey || attachment.ForkPolicy != expected.ForkPolicy ||
			attachment.Revision <= expected.AttachmentRevision || attachment.Mode != "rw" ||
			attachment.GenerationID != "" || attachment.CapturePolicy != "include" {
			return nil, fmt.Errorf("%w: target Worker did not authorize the exact product attachment", ErrConflict)
		}
		if active && (attachment.State != "attached" || volume.HeadResourceID == "" || volume.GenerationID == "") ||
			!active && !oneOf(attachment.State, "reserved", "attached") ||
			volume.CapacityBytes != expected.CapacityBytes && (active || volume.CapacityBytes != 0) {
			return nil, fmt.Errorf("%w: target Worker product volume writer is unproven", ErrConflict)
		}
		if volume.CapacityBytes == 0 {
			volume.CapacityBytes = expected.CapacityBytes
		}
	}
	return observed.Volumes, nil
}

func commitMigrationVolumes(ctx context.Context, tx *sql.Tx, m MachineMigration) error {
	selected, err := migrationVolumes(ctx, tx, m.Ticket.ID)
	if err != nil {
		return err
	}
	if err := migrationSourceVolumes(selected, m.Evidence.Receipts[rt.MigrationHoldSource].Details); err != nil {
		return err
	}
	observed, err := targetMigrationVolumes(selected, m, m.Evidence.Receipts[rt.MigrationPrepareTarget], false)
	if err != nil {
		return err
	}
	source, target := m.Ticket.Source, m.Ticket.Target
	for i, volume := range observed {
		prior := selected[i]
		raw, err := json.Marshal(volume)
		if err != nil {
			return err
		}
		if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE volumes SET runtime_instance_id=?,runtime_bundle_id=?,revision=?,worker_receipt_json=?
			WHERE id=? AND owner_id=? AND runtime_instance_id=? AND runtime_bundle_id=? AND state='available' AND revision=?`,
			target.RuntimeInstanceID, target.BundleID, volume.Revision, string(raw), volume.ID, prior.OwnerID,
			source.RuntimeInstanceID, source.BundleID, prior.Revision)); err != nil {
			return err
		}
		if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE volume_attachments SET binding_id=?,revision=?
			WHERE id=? AND volume_id=? AND binding_id=? AND machine_id=? AND state='reserved' AND revision=?`,
			target.BindingID, volume.Attachments[0].Revision, prior.AttachmentID, prior.ID, source.BindingID, m.Ticket.MachineID,
			prior.AttachmentRevision)); err != nil {
			return err
		}
	}
	return nil
}

func activateMigrationVolumes(ctx context.Context, tx *sql.Tx, m MachineMigration, receipt rt.MigrationReceipt) error {
	selected, err := migrationVolumes(ctx, tx, m.Ticket.ID)
	if err != nil {
		return err
	}
	observed, err := targetMigrationVolumes(selected, m, receipt, true)
	if err != nil {
		return err
	}
	for _, volume := range observed {
		raw, err := json.Marshal(volume)
		if err != nil {
			return err
		}
		if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE volumes SET revision=?,worker_receipt_json=?
			WHERE id=? AND owner_id=? AND runtime_instance_id=? AND runtime_bundle_id=? AND state='available' AND revision<=?`,
			volume.Revision, string(raw), volume.ID, volume.OwnerID, m.Ticket.Target.RuntimeInstanceID, m.Ticket.Target.BundleID, volume.Revision)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CheckVolumeMutationTx(ctx context.Context, tx *sql.Tx, op Operation, id string, route rt.VolumeRoute) error {
	if id == "" {
		return nil
	}
	var active, machine string
	err := tx.QueryRowContext(ctx, `SELECT o.id,o.machine_id FROM create_volume_claims c JOIN operations o ON o.id=c.operation_id
		WHERE c.volume_id=? AND o.id!=?`, id, op.ID).Scan(&active, &machine)
	if err == nil {
		return &ActiveOperationError{MachineID: machine, OperationID: active}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT j.operation_id,j.machine_id FROM machine_migration_volumes v
		JOIN machine_migrations j USING(operation_id) JOIN operation_locks l USING(operation_id)
		WHERE v.volume_id=? LIMIT 1`, id).Scan(&active, &machine)
	if err == nil {
		return &ActiveOperationError{MachineID: machine, OperationID: active}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var exact bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM volumes
		WHERE id=? AND owner_id=? AND runtime_instance_id=? AND runtime_bundle_id=? AND state='available')`,
		id, op.PrincipalID, route.RuntimeInstanceID, route.RuntimeBundleID).Scan(&exact); err != nil {
		return err
	}
	if !exact {
		return fmt.Errorf("%w: product volume route changed", ErrConflict)
	}
	return nil
}
