package customsmolvm

import (
	"context"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

func (a *Adapter) DiskBackup(ctx context.Context, in rt.DiskBackupRequest) (rt.DiskBackupReceipt, error) {
	if a.WorkerSocket() == "" {
		return rt.DiskBackupReceipt{}, rt.ErrUnsupported
	}
	if !nodeproto.OwnsManagedInstance(a.route.InstanceID, in.Expected.InstanceID) {
		return rt.DiskBackupReceipt{}, rt.ErrConflict
	}
	return (workerclient.Client{Socket: a.WorkerSocket(), Bundle: a.route.Bundle}).DiskBackup(ctx, in)
}
