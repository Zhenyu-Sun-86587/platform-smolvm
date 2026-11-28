package customsmolvm

import (
	"context"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

var _ rt.BucketStorage = (*Adapter)(nil)

func (a *Adapter) bucketControl(instance string) (wc.Client, error) {
	if a.route.WorkerSocket == "" {
		return wc.Client{}, rt.ErrUnsupported
	}
	if !nodeproto.OwnsManagedInstance(a.route.InstanceID, instance) {
		return wc.Client{}, rt.ErrConflict
	}
	return wc.Client{Socket: a.route.WorkerSocket, Bundle: a.route.Bundle}, nil
}

func (a *Adapter) BucketStatus(ctx context.Context, in rt.ExecutionRef) (rt.BucketStorageStatus, error) {
	client, err := a.bucketControl(in.InstanceID)
	if err != nil {
		return rt.BucketStorageStatus{}, err
	}
	return client.BucketStatus(ctx, in)
}

func (a *Adapter) BucketConfigure(ctx context.Context, in rt.BucketStorageRequest) (rt.BucketStorageStatus, error) {
	client, err := a.bucketControl(in.InstanceID)
	if err != nil {
		return rt.BucketStorageStatus{}, err
	}
	return client.BucketConfigure(ctx, in)
}
