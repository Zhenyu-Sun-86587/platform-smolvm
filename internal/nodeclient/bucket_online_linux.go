package nodeclient

import (
	"context"

	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

var _ rt.BucketStorage = (*Adapter)(nil)

func (a *Adapter) BucketStatus(ctx context.Context, in rt.ExecutionRef) (rt.BucketStorageStatus, error) {
	out, err := workerCall[rt.ExecutionRef, rt.BucketStorageStatus](ctx, a, "bucket-status", in)
	return out, wc.BucketFault(err)
}

func (a *Adapter) BucketConfigure(ctx context.Context, in rt.BucketStorageRequest) (rt.BucketStorageStatus, error) {
	out, err := workerCall[rt.BucketStorageRequest, rt.BucketStorageStatus](ctx, a, "bucket-configure", in)
	return out, wc.BucketFault(err)
}
