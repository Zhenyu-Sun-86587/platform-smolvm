package workerclient

import (
	"context"
	"encoding/json"

	rt "sandbox-platform/internal/runtime"
)

const diskBackupMethod = "DiskBackup"

func (c Client) DiskBackup(ctx context.Context, in rt.DiskBackupRequest) (rt.DiskBackupReceipt, error) {
	var out rt.DiskBackupReceipt
	raw, _, err := c.call(ctx, request{
		Method: diskBackupMethod, OperationID: in.AttemptID,
		Expected: &Execution{InstanceID: in.Expected.InstanceID, IncarnationID: in.Expected.IncarnationID, Epoch: in.Expected.ExecutionEpoch},
		Payload: struct {
			Action            string `json:"action"`
			AttemptID         string `json:"attempt_id"`
			BackupID          string `json:"backup_id"`
			OwnerEpoch        int64  `json:"owner_epoch"`
			BindingGeneration int64  `json:"binding_generation"`
		}{in.Action, in.AttemptID, in.BackupID, in.OwnerEpoch, in.BindingGeneration},
	}, nil, nil)
	if err == nil {
		err = workerReplyError(diskBackupMethod, json.Unmarshal(raw, &out))
	}
	return out, err
}
