package customsmolvm

import (
	"context"
	"io"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

var (
	_ rt.BucketStorage   = (*Adapter)(nil)
	_ rt.SavedFileReader = (*Adapter)(nil)
)

func (a *Adapter) workerForInstance(instance string) (wc.Client, error) {
	if a.route.WorkerSocket == "" {
		return wc.Client{}, rt.ErrUnsupported
	}
	if !nodeproto.OwnsManagedInstance(a.route.InstanceID, instance) {
		return wc.Client{}, rt.ErrConflict
	}
	return wc.Client{Socket: a.route.WorkerSocket, Bundle: a.route.Bundle}, nil
}

func (a *Adapter) BucketStatus(ctx context.Context, in rt.ExecutionRef) (rt.BucketStorageStatus, error) {
	client, err := a.workerForInstance(in.InstanceID)
	if err != nil {
		return rt.BucketStorageStatus{}, err
	}
	return client.BucketStatus(ctx, in)
}

func (a *Adapter) BucketConfigure(ctx context.Context, in rt.BucketStorageRequest) (rt.BucketStorageStatus, error) {
	client, err := a.workerForInstance(in.InstanceID)
	if err != nil {
		return rt.BucketStorageStatus{}, err
	}
	return client.BucketConfigure(ctx, in)
}

func (a *Adapter) DiskBackup(ctx context.Context, in rt.DiskBackupRequest) (rt.DiskBackupReceipt, error) {
	client, err := a.workerForInstance(in.Expected.InstanceID)
	if err != nil {
		return rt.DiskBackupReceipt{}, err
	}
	return client.DiskBackup(ctx, in)
}

func (a *Adapter) ReadSavedFiles(ctx context.Context, in rt.SavedFileRequest, out io.Writer) (rt.SavedFileResult, error) {
	client, err := a.workerForInstance(in.InstanceID)
	if err != nil {
		return rt.SavedFileResult{}, err
	}
	return client.ReadSavedFiles(ctx, in, out)
}

func (a *Adapter) WaitOperationChange(ctx context.Context, change rt.OperationChange) (bool, error) {
	return (wc.Client{Socket: a.WorkerSocket(), Bundle: a.route.Bundle}).WaitOperationChange(ctx, change)
}
