package nodeclient

import (
	"context"
	"errors"
	"io"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

var _ rt.SavedFileReader = (*Adapter)(nil)

func (a *Adapter) ReadSavedFiles(ctx context.Context, in rt.SavedFileRequest, out io.Writer) (rt.SavedFileResult, error) {
	r, size, _, err := backupStream(ctx, a, nodeproto.SavedFilesPath, in)
	if err != nil {
		var fault *nodeproto.Failure
		if errors.As(err, &fault) && nodeproto.SavedFileFault(fault.Code) {
			return rt.SavedFileResult{}, &rt.Error{Code: fault.Code, Message: savedFileFaultMessage(fault.Code)}
		}
		return rt.SavedFileResult{}, err
	}
	defer r.Close()
	return rt.ReadSavedFileFrame(ctx, r, size, in, out)
}

func savedFileFaultMessage(code string) string {
	switch code {
	case "FILE_TYPE":
		return "The saved path has an unsupported file type."
	case "FILE_TOO_LARGE":
		return "The saved read exceeds its limit."
	case "FILE_RANGE":
		return "The requested range falls outside the saved file."
	default:
		return "This path is unavailable in the saved filesystem."
	}
}
