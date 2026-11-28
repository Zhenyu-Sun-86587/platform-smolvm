package nodeclient

import (
	"context"

	rt "sandbox-platform/internal/runtime"
)

func (a *Adapter) DiskBackup(ctx context.Context, in rt.DiskBackupRequest) (rt.DiskBackupReceipt, error) {
	return workerCall[rt.DiskBackupRequest, rt.DiskBackupReceipt](ctx, a, "disk-backup", in)
}
