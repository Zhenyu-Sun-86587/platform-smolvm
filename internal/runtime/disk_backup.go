package runtime

import "context"

const (
	DiskBackupOperation = "machine_disk_backup"
	DiskBackupCapture   = "capture"
	DiskBackupRestore   = "restore"
	DiskBackupDelete    = "delete"
)

type DiskBackupControl interface {
	DiskBackup(context.Context, DiskBackupRequest) (DiskBackupReceipt, error)
}

type DiskBackupRequest struct {
	Action            string       `json:"action"`
	AttemptID         string       `json:"attempt_id"`
	BackupID          string       `json:"backup_id"`
	SourceBundle      string       `json:"source_bundle_digest,omitempty"`
	Expected          ExecutionRef `json:"expected"`
	OwnerEpoch        int64        `json:"owner_epoch"`
	BindingGeneration int64        `json:"binding_generation"`
}

type DiskBackupDisk struct {
	DeviceID      string `json:"device_id"`
	Role          string `json:"role"`
	VolumeID      string `json:"volume_id,omitempty"`
	GenerationID  string `json:"generation_id"`
	ReadOnly      bool   `json:"read_only"`
	CapacityBytes uint64 `json:"capacity_bytes"`
}

type DiskBackupReceipt struct {
	Phase              string              `json:"phase"`
	AttemptID          string              `json:"attempt_id"`
	BackupID           string              `json:"backup_id"`
	Disks              []DiskBackupDisk    `json:"disks,omitempty"`
	VolumeObservations []VolumeObservation `json:"volume_observations,omitempty"`
	ErrorCode          string              `json:"error_code,omitempty"`
	Error              string              `json:"error,omitempty"`
}
