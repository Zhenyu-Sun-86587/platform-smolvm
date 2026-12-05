package runtime

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
)

// SavedFileReader reads the original execution's immutable StatePoint without
// acquiring access to the live Guest. The source operation and manifest digest
// pin the capture across alias, binding, and execution changes.
type SavedFileReader interface {
	ReadSavedFiles(context.Context, SavedFileRequest, io.Writer) (SavedFileResult, error)
}

type SavedFileRequest struct {
	CaptureID         string `json:"capture_id"`
	ManifestDigest    string `json:"manifest_digest"`
	SourceOperationID string `json:"source_operation_id"`
	SourceBundle      string `json:"source_bundle_digest,omitempty"`
	InstanceID        string `json:"instance_id"`
	Operation         string `json:"operation"`
	Path              []byte `json:"path,omitempty"`
	Cursor            []byte `json:"cursor,omitempty"`
	Limit             int    `json:"limit,omitempty"`
	Offset            int64  `json:"offset,omitempty"`
	Length            *int64 `json:"length,omitempty"`
	Follow            bool   `json:"follow,omitempty"`
}

type SavedFileResult struct {
	CaptureID  string           `json:"capture_id"`
	Scope      []string         `json:"scope"`
	Mounts     []SavedFileMount `json:"mounts,omitempty"`
	Items      []SavedFileEntry `json:"items,omitempty"`
	NextCursor []byte           `json:"next_cursor,omitempty"`
	Entry      *SavedFileEntry  `json:"entry,omitempty"`
	Path       string           `json:"path,omitempty"`
	PathBytes  []byte           `json:"path_bytes,omitempty"`
	Bytes      int64            `json:"bytes"`
	SHA256     string           `json:"sha256,omitempty"`
}

type SavedFileMount struct {
	Path         string `json:"path"`
	PathBytes    []byte `json:"path_bytes"`
	VolumeID     string `json:"volume_id,omitempty"`
	GenerationID string `json:"generation_id,omitempty"`
	Filesystem   string `json:"filesystem"`
	Reason       string `json:"reason,omitempty"`
}

type SavedFileEntry struct {
	Path         string `json:"path"`
	PathBytes    []byte `json:"path_bytes"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	Size         int64  `json:"size"`
	Mode         uint32 `json:"mode"`
	ModifiedUnix int64  `json:"modified_unix,omitempty"`
}

// ReadSavedFileFrame uses one seekable Worker descriptor for both bounded
// metadata and the streamed body. A Node transports the same framing.
func ReadSavedFileFrame(ctx context.Context, src io.Reader, size int64, in SavedFileRequest, dst io.Writer) (SavedFileResult, error) {
	var result SavedFileResult
	var prefix [4]byte
	if _, err := io.ReadFull(src, prefix[:]); err != nil {
		return result, err
	}
	metadataSize := int64(binary.BigEndian.Uint32(prefix[:]))
	if metadataSize <= 0 || metadataSize > 4<<20 || metadataSize > size-4 {
		return result, errors.New("invalid saved file metadata size")
	}
	raw := make([]byte, metadataSize)
	if _, err := io.ReadFull(src, raw); err != nil {
		return result, err
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, err
	}
	if result.CaptureID != in.CaptureID || result.Bytes != size-4-metadataSize || result.Bytes > 4<<30 ||
		(result.Bytes != 0 && in.Operation != "read" && in.Operation != "archive") {
		return result, errors.New("saved file receipt or size differs")
	}
	if dst == nil {
		if in.Operation == "read" || in.Operation == "archive" {
			return result, errors.New("saved file download requires a writer")
		}
		dst = io.Discard
	}
	if err := copySavedFile(ctx, src, dst, result, in.Operation); err != nil {
		return result, err
	}
	return result, nil
}
