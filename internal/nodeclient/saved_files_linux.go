package nodeclient

import (
	"context"
	"io"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

var _ rt.SavedFileReader = (*Adapter)(nil)

func (a *Adapter) ReadSavedFiles(ctx context.Context, in rt.SavedFileRequest, out io.Writer) (rt.SavedFileResult, error) {
	r, size, _, err := backupStream(ctx, a, nodeproto.SavedFilesPath, in)
	if err != nil {
		return rt.SavedFileResult{}, err
	}
	defer r.Close()
	return rt.ReadSavedFileFrame(ctx, r, size, in, out)
}
