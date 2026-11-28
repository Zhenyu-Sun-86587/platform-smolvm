package customsmolvm

import (
	"context"
	"io"
	"strings"

	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

var _ rt.SavedFileReader = (*Adapter)(nil)

func (a *Adapter) ReadSavedFiles(ctx context.Context, in rt.SavedFileRequest, out io.Writer) (rt.SavedFileResult, error) {
	if a.route.WorkerSocket == "" {
		return rt.SavedFileResult{}, rt.ErrUnsupported
	}
	prefix := "i-" + a.route.InstanceID + "-"
	digest, exists := strings.CutPrefix(in.InstanceID, prefix)
	if !exists || len(digest) != 64 || strings.IndexFunc(digest, func(ch rune) bool {
		return !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f')
	}) >= 0 {
		return rt.SavedFileResult{}, rt.ErrConflict
	}
	return (workerclient.Client{Socket: a.route.WorkerSocket, Bundle: a.route.Bundle}).ReadSavedFiles(ctx, in, out)
}
