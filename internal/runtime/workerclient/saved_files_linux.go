package workerclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	rt "sandbox-platform/internal/runtime"
)

func (c Client) OpenSavedFiles(ctx context.Context, in rt.SavedFileRequest) (*os.File, int64, error) {
	if in.SourceBundle != "" {
		c.Bundle, in.SourceBundle = in.SourceBundle, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, 0, err
	}
	job := hex.EncodeToString(token[:])
	input := struct {
		rt.SavedFileRequest
		JobID string `json:"job_id"`
	}{in, job}
	finished := false
	defer func() {
		if finished {
			return
		}
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		_, _, _ = c.call(cleanup, request{Method: "CancelSavedFiles",
			Payload: map[string]string{"job_id": job, "capture_id": in.CaptureID}}, nil, nil)
	}()
	if _, _, err := c.call(ctx, request{Method: "PrepareSavedFiles", Payload: input}, nil, nil); err != nil {
		return nil, 0, savedFilesFault(err)
	}
	var raw json.RawMessage
	var file *os.File
	ticker := time.NewTicker(60 * time.Millisecond)
	defer ticker.Stop()
	for {
		var err error
		raw, file, err = c.call(ctx, request{Method: "ReadSavedFiles", Payload: map[string]string{"job_id": job}},
			nil, &descriptor{ResourceID: in.CaptureID, Role: "saved_files"})
		if err == nil {
			finished = true
			break
		}
		var fault *Fault
		if !errors.As(err, &fault) || fault.Code != "E_SAVED_FILE_PENDING" {
			return nil, 0, savedFilesFault(err)
		}
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-ticker.C:
		}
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

func savedFilesFault(err error) error {
	var fault *Fault
	if !errors.As(err, &fault) {
		return err
	}
	switch fault.Code {
	case "E_CAPABILITY_UNSUPPORTED", "E_UNKNOWN_METHOD":
		return rt.ErrUnsupported
	case "E_NOT_FOUND":
		return rt.ErrNotFound
	case "E_INVALID_REQUEST":
		return rt.ErrInvalid
	case "E_PERMISSION_DENIED", "E_STATE_CONFLICT":
		return rt.ErrConflict
	case "E_SAVED_FILE_CANCELLED":
		return context.Canceled
	case "E_SAVED_FILE_TIMEOUT":
		return context.DeadlineExceeded
	case "E_SAVED_FILE_UNAVAILABLE", "E_RESOURCE_LIMIT", "E_FILE_NOT_FOUND", "E_FILE_TYPE", "E_FILE_TOO_LARGE", "E_FILE_RANGE":
		return &rt.Error{Code: fault.Code[2:], Message: fault.Message}
	default:
		return err
	}
}

func (c Client) ReadSavedFiles(ctx context.Context, in rt.SavedFileRequest, out io.Writer) (rt.SavedFileResult, error) {
	file, size, err := c.OpenSavedFiles(ctx, in)
	if err != nil {
		return rt.SavedFileResult{}, err
	}
	defer file.Close()
	return rt.ReadSavedFileFrame(ctx, file, size, in, out)
}
