package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"

	rt "sandbox-platform/internal/runtime"
)

func (c Client) OpenSavedFiles(ctx context.Context, in rt.SavedFileRequest) (*os.File, int64, error) {
	raw, file, err := c.call(ctx, request{Method: "ReadSavedFiles", Payload: in}, nil,
		&descriptor{ResourceID: in.CaptureID, Role: "saved_files"})
	if err != nil {
		var fault *Fault
		if errors.As(err, &fault) {
			switch fault.Code {
			case "E_CAPABILITY_UNSUPPORTED", "E_UNKNOWN_METHOD":
				return nil, 0, rt.ErrUnsupported
			case "E_NOT_FOUND":
				return nil, 0, rt.ErrNotFound
			case "E_INVALID_REQUEST":
				return nil, 0, rt.ErrInvalid
			case "E_PERMISSION_DENIED", "E_STATE_CONFLICT":
				return nil, 0, rt.ErrConflict
			case "E_SAVED_FILE_UNAVAILABLE", "E_FILE_TYPE", "E_FILE_TOO_LARGE", "E_FILE_RANGE":
				return nil, 0, &rt.Error{Code: fault.Code[2:], Message: fault.Message}
			}
		}
		return nil, 0, err
	}
	var receipt struct {
		CaptureID string `json:"capture_id"`
		Bytes     int64  `json:"bytes"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.CaptureID != in.CaptureID || !readOnlyFile(file) {
		_ = file.Close()
		return nil, 0, errors.New("invalid Worker saved files descriptor")
	}
	info, err := file.Stat()
	if err != nil || receipt.Bytes != info.Size() || receipt.Bytes < 5 || receipt.Bytes > 4<<30+4<<20+4 {
		_ = file.Close()
		return nil, 0, errors.New("invalid Worker saved files frame size")
	}
	return file, receipt.Bytes, nil
}

func (c Client) ReadSavedFiles(ctx context.Context, in rt.SavedFileRequest, out io.Writer) (rt.SavedFileResult, error) {
	file, size, err := c.OpenSavedFiles(ctx, in)
	if err != nil {
		return rt.SavedFileResult{}, err
	}
	defer file.Close()
	return rt.ReadSavedFileFrame(ctx, file, size, in, out)
}
