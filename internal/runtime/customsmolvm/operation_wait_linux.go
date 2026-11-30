package customsmolvm

import (
	"context"

	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

func (a *Adapter) WaitOperationChange(ctx context.Context, change rt.OperationChange) (bool, error) {
	client := workerclient.Client{Socket: a.WorkerSocket(), Bundle: a.route.Bundle}
	return client.WaitOperationChange(ctx, change)
}
