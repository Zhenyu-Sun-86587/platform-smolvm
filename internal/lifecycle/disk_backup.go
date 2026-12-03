package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/volumes"
)

func (j *Job) CommitDiskBackupRestore(ctx context.Context, receipt rt.DiskBackupReceipt) error {
	j.Intent.DiskBackup = &receipt
	j.Intent.Stage = "disk_backup_restored"
	j.Intent.Target = "running"
	return j.transition(ctx, registry.TransitionRequest{
		State: registry.Observing, Stage: j.Intent.Stage, Dispatch: JSON(j.Intent), Effect: registry.EffectPartial,
		Result: JSON(j.diskBackupRestoreResult(nil)), Apply: j.applyDiskBackupVolumes,
	})
}

func (j *Job) applyDiskBackupVolumes(ctx context.Context, tx *sql.Tx) error {
	binding := j.Binding
	route := rt.VolumeRoute{RuntimeInstanceID: binding.RuntimeInstanceID, RuntimeBundleID: binding.RuntimeBundleID}
	seen := map[string]bool{}
	for _, v := range j.Intent.DiskBackup.VolumeObservations {
		if v.ID == "" || seen[v.ID] || v.BundleDigest != route.RuntimeBundleID || v.RouteID != "deep" ||
			v.HeadResourceID == "" || v.GenerationID == "" || v.Revision < 1 {
			return registry.ErrConflict
		}
		seen[v.ID] = true
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT v.name FROM volumes v JOIN volume_attachments a ON a.volume_id=v.id
			WHERE v.id=? AND v.owner_id=? AND v.runtime_instance_id=? AND v.runtime_bundle_id=?
				AND a.machine_id=? AND a.binding_id=? AND a.state='reserved'`,
			v.ID, v.OwnerID, route.RuntimeInstanceID, route.RuntimeBundleID, binding.MachineID, binding.ID).Scan(&name); err != nil {
			return err
		}
		if err := volumes.Apply(ctx, tx, route, name, binding.MachineID, binding.ID, "", "disk_backup_restore", v); err != nil {
			return err
		}
	}
	return nil
}

func (j *Job) ColdStartDiskBackup(ctx context.Context) error {
	if j.Op.Kind != rt.DiskBackupOperation || j.Intent.DiskBackup == nil ||
		j.Intent.DiskBackup.Phase != "restored" || j.Intent.DiskBackup.AttemptID != j.Op.ID {
		return registry.ErrConflict
	}
	machine, err := j.DB.GetMachine(ctx, j.Op.MachineID)
	if err != nil {
		return err
	}
	var request Create
	if err := json.Unmarshal(machine.Spec, &request); err != nil {
		return err
	}
	if request.BootMode != rt.BootSystem || machine.CurrentBinding == nil || machine.CurrentBinding.ID != j.Binding.ID ||
		machine.BindingGeneration != j.Op.BindingGeneration {
		j.Written = j.Intent.Launch != nil
		return j.fail(ctx, &Failure{"DISK_BACKUP_WRITER_CHANGED", "The restored disks have no matching System machine to start."})
	}
	request.Name = machine.Name
	j.Runtime, err = j.ForBinding(j.Binding)
	return j.driveSystemLaunch(ctx, request, err)
}

func (j *Job) diskBackupRestoreResult(launch map[string]any) map[string]any {
	result := map[string]any{
		"machine_id": j.Op.MachineID,
		"backup_id":  j.Intent.DiskBackup.BackupID,
		"restore":    j.Intent.DiskBackup,
	}
	for key, value := range launch {
		result[key] = value
	}
	return result
}

type diskBackupWriter struct {
	rt.DiskBackupDisk
	WritableHeadID string `json:"writable_head_id,omitempty"`
}

func verifyDiskBackupLaunch(receipt *rt.DiskBackupReceipt, inventory rt.NativeInventory) ([]diskBackupWriter, error) {
	invalid := &Failure{"RECOVERY_REQUIRED", "The verified System launch does not use every restored disk writer."}
	if len(inventory.ForkEvidence().Disks) != len(receipt.Disks) {
		return nil, invalid
	}
	byDevice := map[string]*rt.NativeBlock{}
	for _, device := range inventory.Inventory.Devices {
		if device.VirtioType == 2 && device.Block != nil && device.Block.ManagedAttachment != nil {
			byDevice[device.Block.ManagedAttachment.DeviceID] = device.Block
		}
	}
	observedHeads := map[string]string{}
	for _, volume := range receipt.VolumeObservations {
		observedHeads[volume.ID] = volume.HeadResourceID
	}
	writers := make([]diskBackupWriter, 0, len(receipt.Disks))
	for _, disk := range receipt.Disks {
		block := byDevice[disk.DeviceID]
		if block == nil || block.CapacityBytes != disk.CapacityBytes || block.ReadOnly != disk.ReadOnly {
			return nil, invalid
		}
		attachment := block.ManagedAttachment
		if attachment.Role != disk.Role || attachment.VolumeID != disk.VolumeID ||
			attachment.GenerationID != disk.GenerationID {
			return nil, invalid
		}
		if head, ok := observedHeads[disk.VolumeID]; ok && head != attachment.WritableHeadID {
			return nil, invalid
		}
		writers = append(writers, diskBackupWriter{DiskBackupDisk: disk, WritableHeadID: attachment.WritableHeadID})
	}
	return writers, nil
}
