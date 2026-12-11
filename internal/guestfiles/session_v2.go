package guestfiles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/handoff"
	"sandbox-platform/internal/lifecycle"
	rt "sandbox-platform/internal/runtime"
)

const (
	CapabilityV2          = "system-file-transfer-v2"
	CapabilityDesktopDrop = "system-file-desktop-drop-v1"
	MaxV2Bytes            = 4 << 30
	MaxV2Page             = 200
)

type FilePath struct {
	Path      string `json:"path"`
	PathBytes []byte `json:"path_bytes"`
}

type FileEntry struct {
	FilePath
	Name         string     `json:"name"`
	Type         string     `json:"type"`
	Size         int64      `json:"size"`
	Mode         uint32     `json:"mode"`
	ModifiedAt   *time.Time `json:"modified_at,omitempty"`
	ModifiedUnix int64      `json:"modified_unix,omitempty"`
}

type FilePage struct {
	Items      []FileEntry `json:"items"`
	NextCursor []byte      `json:"next_cursor,omitempty"`
	View       *FileView   `json:"view,omitempty"`
}

type FileView struct {
	SourceKind string              `json:"source_kind"`
	CaptureID  string              `json:"capture_id"`
	ViewID     string              `json:"view_id"`
	CapturedAt time.Time           `json:"captured_at"`
	ReadOnly   bool                `json:"read_only"`
	Scope      []string            `json:"scope"`
	Mounts     []rt.SavedFileMount `json:"mounts,omitempty"`
}

type V2Capabilities struct {
	Version           int      `json:"version"`
	Operations        []string `json:"operations"`
	Home              string   `json:"home,omitempty"`
	HomeBytes         []byte   `json:"home_bytes,omitempty"`
	WorkspaceHome     string   `json:"workspace_home,omitempty"`
	MaxUploadBytes    int64    `json:"max_upload_bytes"`
	MaxDownloadBytes  int64    `json:"max_download_bytes"`
	MaxArchiveEntries int      `json:"max_archive_entries"`
	DesktopOwner      bool     `json:"desktop_owner,omitempty"`
	HandoffSync       bool     `json:"handoff_sync,omitempty"`
}

type V2Receipt struct {
	FilePath
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type V2Operation struct {
	Operation        string `json:"operation"`
	Path             string `json:"path,omitempty"`
	PathBytes        []byte `json:"path_bytes,omitempty"`
	Destination      string `json:"destination,omitempty"`
	DestinationBytes []byte `json:"destination_bytes,omitempty"`
	Recursive        bool   `json:"recursive,omitempty"`
	Overwrite        string `json:"overwrite,omitempty"`
}

type V2Write struct {
	Path         []byte `json:"path_bytes"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	Overwrite    string `json:"overwrite"`
	Follow       bool   `json:"follow"`
	Archive      bool   `json:"archive"`
	DesktopOwner bool   `json:"-"`
}

type v2Request struct {
	Operation   string `json:"operation"`
	Path        []byte `json:"path,omitempty"`
	Destination []byte `json:"destination,omitempty"`
	Data        []byte `json:"data,omitempty"`
	After       []byte `json:"after,omitempty"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256,omitempty"`
	Overwrite   string `json:"overwrite,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	Offset      int64  `json:"offset"`
	Length      *int64 `json:"length,omitempty"`
	Follow      bool                `json:"follow"`
	Archive     bool                `json:"archive"`
	Recursive   bool                `json:"recursive"`
	IncludeGit  *bool               `json:"include_git,omitempty"`
	All         *bool               `json:"all,omitempty"`
	Excludes    []string            `json:"excludes,omitempty"`
	Owner       string              `json:"owner,omitempty"`
	Blobs       []handoff.FetchBlob `json:"blobs,omitempty"`
}

func ValidateV2Path(raw []byte, root bool) error {
	if len(raw) == 0 || len(raw) > 4096 || raw[0] != '/' || bytes.IndexByte(raw, 0) != -1 ||
		!root && len(raw) == 1 || path.Clean(string(raw)) != string(raw) {
		return rt.ErrInvalid
	}
	return nil
}

func ValidV2SHA256(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && strings.ToLower(value) == value
}

func (s *Session) CapabilitiesV2() (V2Capabilities, error) {
	if s.version < 2 {
		return V2Capabilities{Version: s.version, Operations: []string{"list", "read", "write"}, MaxUploadBytes: MaxUpload, MaxDownloadBytes: MaxDownload}, nil
	}
	var out V2Capabilities
	err := s.v2Query(v2Request{Operation: "capabilities"}, &out)
	if err != nil {
		return V2Capabilities{}, err
	}
	if out.MaxUploadBytes != MaxV2Bytes || out.MaxDownloadBytes != MaxV2Bytes ||
		out.MaxArchiveEntries <= 0 || ValidateV2Path(out.HomeBytes, true) != nil || out.Home == "" {
		return V2Capabilities{}, protocolError("invalid v2 capabilities")
	}
	out.Version = 2
	out.Operations = []string{"list", "stat", "exists", "realpath", "read", "write", "archive", "mkdir", "remove", "copy", "rename", "cancel"}
	out.DesktopOwner = out.DesktopOwner && s.desktopDrop
	out.HandoffSync = out.HandoffSync && s.handoffSync
	return out, nil
}

func (s *Session) ListV2(target []byte, limit int, after []byte) (FilePage, error) {
	var out FilePage
	if ValidateV2Path(target, true) != nil || limit < 1 || limit > MaxV2Page ||
		after != nil && (ValidateV2Path(after, false) != nil || path.Dir(string(after)) != string(target)) {
		return out, rt.ErrInvalid
	}
	if err := s.v2Query(v2Request{Operation: "list", Path: target, Limit: limit, After: after}, &out); err != nil {
		return out, err
	}
	if out.Items == nil || len(out.Items) > limit {
		return out, protocolError("invalid v2 listing")
	}
	last := after
	for i := range out.Items {
		entry := &out.Items[i]
		if err := checkEntry(entry); err != nil {
			return out, err
		}
		if path.Dir(string(entry.PathBytes)) != string(target) || bytes.Compare(entry.PathBytes, last) <= 0 {
			return out, protocolError("nonascending v2 path or unexpected listing parent")
		}
		last = entry.PathBytes
	}
	if out.NextCursor != nil && (len(out.Items) == 0 || !bytes.Equal(out.NextCursor, last)) {
		return out, protocolError("invalid v2 listing cursor")
	}
	return out, nil
}

func (s *Session) StatV2(target []byte, follow bool) (FileEntry, error) {
	var out FileEntry
	if ValidateV2Path(target, true) != nil {
		return out, rt.ErrInvalid
	}
	if err := s.v2Query(v2Request{Operation: "stat", Path: target, Follow: follow}, &out); err != nil {
		return out, err
	}
	if !bytes.Equal(target, out.PathBytes) {
		return out, protocolError("v2 stat path did not match")
	}
	return out, checkEntry(&out)
}

func (s *Session) RealpathV2(target []byte) (FilePath, error) {
	var out FilePath
	if ValidateV2Path(target, true) != nil {
		return out, rt.ErrInvalid
	}
	if err := s.v2Query(v2Request{Operation: "realpath", Path: target}, &out); err != nil {
		return out, err
	}
	return out, checkFilePath(out)
}

func (s *Session) startV2() error {
	if s.version < 2 {
		return &rt.CapabilityError{Capability: CapabilityV2, Status: rt.Capability{
			Status: "unsupported", ReasonCode: "GUEST_FILE_TRANSFER_V2_UNSUPPORTED",
			Message: "This execution does not advertise System Guest file transfer v2.",
		}}
	}
	if err := s.authorize(); err != nil {
		return err
	}
	s.v2Watch.Do(func() { go s.watchV2Authority() })
	return nil
}

func (s *Session) watchV2Authority() {
	ticker := time.NewTicker(authorizeEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if err := s.reauthorize(s.ctx); err != nil {
				s.cancelCause(err)
				return
			}
		}
	}
}

func (s *Session) v2BeforeCommit(err error) error {
	if cause := context.Cause(s.ctx); cause != nil {
		return cause
	}
	return err
}

func (s *Session) v2Query(req v2Request, out any) error {
	if err := s.startV2(); err != nil {
		return err
	}
	reply, err := s.exchange(request{Method: "system_files_v2", V2: &req}, listLimit)
	if err != nil {
		return s.v2BeforeCommit(err)
	}
	if err := s.authorize(); err != nil {
		return err
	}
	return decodeV2(reply, out)
}

func (s *Session) ReadV2(target []byte, offset int64, length *int64, archive bool, dst io.Writer) (V2Receipt, error) {
	var result V2Receipt
	if ValidateV2Path(target, !archive) != nil || offset < 0 || length != nil && *length < 0 ||
		archive && (offset != 0 || length != nil) {
		return result, rt.ErrInvalid
	}
	if err := s.startV2(); err != nil {
		return result, s.v2BeforeCommit(err)
	}
	method := "read"
	if archive {
		method = "archive"
	}
	req := v2Request{Operation: method, Path: target, Offset: offset, Length: length}
	if _, err := s.write(request{Method: "system_files_v2", V2: &req}); err != nil {
		return result, s.v2BeforeCommit(err)
	}
	var total int64
	hash := sha256.New()
	for {
		reply, err := s.read(frameLimit)
		if err != nil {
			return result, s.v2BeforeCommit(err)
		}
		if err := s.recheck(); err != nil {
			return result, s.v2BeforeCommit(err)
		}
		if reply.Status != "data_chunk" {
			if err := s.authorize(); err != nil {
				return result, err
			}
			if err := decodeV2(reply, &result); err != nil {
				return result, s.v2BeforeCommit(err)
			}
			if result.Bytes != total || result.SHA256 != hex.EncodeToString(hash.Sum(nil)) {
				return result, protocolError("v2 download receipt did not match delivered bytes")
			}
			return result, nil
		}
		var data []byte
		if err := json.Unmarshal(reply.Data, &data); err != nil || len(data) == 0 || len(data) > chunkSize ||
			reply.Done == nil || *reply.Done || int64(len(data)) > MaxV2Bytes-total ||
			length != nil && int64(len(data)) > *length-total {
			return result, protocolError("invalid v2 download chunk")
		}
		n, err := dst.Write(data)
		if err != nil {
			return result, s.v2BeforeCommit(err)
		}
		if n != len(data) {
			return result, io.ErrShortWrite
		}
		_, _ = hash.Write(data)
		total += int64(n)
	}
}

func (s *Session) WriteV2(in V2Write, src io.Reader, progress func(int64)) (V2Receipt, error) {
	var result V2Receipt
	if ValidateV2Path(in.Path, in.Archive) != nil || in.Size < 0 || !ValidV2SHA256(in.SHA256) ||
		!v2Overwrite(in.Overwrite) || in.Follow && (in.Archive || in.DesktopOwner) {
		return result, rt.ErrInvalid
	}
	if in.Size > MaxV2Bytes {
		return result, tooLarge("upload", "4 GiB")
	}
	if err := s.startV2(); err != nil {
		return result, s.v2BeforeCommit(err)
	}
	operation := "write_begin"
	if in.DesktopOwner {
		if !s.desktopDrop {
			return result, &rt.CapabilityError{Capability: CapabilityDesktopDrop, Status: rt.Capability{
				Status: "unsupported", ReasonCode: "GUEST_DESKTOP_DROP_UNSUPPORTED",
				Message: "This Guest Agent does not support desktop-owned uploads.",
			}}
		}
		operation = "desktop_write_begin"
	}
	begin := v2Request{Operation: operation, Path: in.Path, Size: in.Size, SHA256: in.SHA256,
		Overwrite: in.Overwrite, Follow: in.Follow, Archive: in.Archive}
	reply, err := s.exchange(request{Method: "system_files_v2", V2: &begin}, frameLimit)
	if err != nil {
		return result, s.v2BeforeCommit(err)
	}
	if err := decodeV2(reply, nil); err != nil {
		return result, s.v2BeforeCommit(err)
	}

	stopBody := func() bool { return true }
	if closer, ok := src.(io.Closer); ok {
		stopBody = context.AfterFunc(s.ctx, func() { _ = closer.Close() })
		defer stopBody()
	}
	hash := sha256.New()
	buf := make([]byte, min(in.Size, chunkSize))
	for remaining := in.Size; remaining > 0; remaining -= int64(len(buf)) {
		buf = buf[:min(remaining, chunkSize)]
		if _, err := io.ReadFull(src, buf); err != nil {
			return result, v2BodyError(s, err, "upload body ended before its declared size")
		}
		if err := s.recheck(); err != nil {
			return result, s.v2BeforeCommit(err)
		}
		chunk := v2Request{Operation: "write_chunk", Data: buf}
		reply, err := s.exchange(request{Method: "system_files_v2", V2: &chunk}, frameLimit)
		if err != nil {
			return result, s.v2BeforeCommit(err)
		}
		if err := decodeV2(reply, nil); err != nil {
			return result, s.v2BeforeCommit(err)
		}
		_, _ = hash.Write(buf)
		if progress != nil {
			progress(in.Size - remaining + int64(len(buf)))
		}
	}
	var extra [1]byte
	if count, err := io.ReadFull(src, extra[:]); count > 0 || !errors.Is(err, io.EOF) {
		return result, v2BodyError(s, err, "upload body does not match its declared size")
	}
	if hex.EncodeToString(hash.Sum(nil)) != in.SHA256 {
		return result, &lifecycle.Failure{Code: "FILE_DIGEST_MISMATCH", Message: "upload SHA-256 does not match the request"}
	}
	stopBody()
	err = s.v2Commit(v2Request{Operation: "write_commit"}, &result)
	if err == nil && (result.Bytes != in.Size || result.SHA256 != in.SHA256 || checkFilePath(result.FilePath) != nil ||
		in.Archive && path.Dir(string(result.PathBytes)) != string(in.Path) ||
		!in.Archive && !in.Follow && !bytes.Equal(result.PathBytes, in.Path)) {
		err = v2Uncertain(protocolError("invalid upload receipt"))
	}
	return result, err
}

func v2BodyError(s *Session, source error, message string) error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	return fmt.Errorf("%w: %s: %v", rt.ErrInvalid, message, source)
}

func (s *Session) MutateV2(in V2Operation) (V2Receipt, error) {
	var result V2Receipt
	if in.Path != "" || in.Destination != "" || ValidateV2Path(in.PathBytes, false) != nil {
		return result, rt.ErrInvalid
	}
	switch in.Operation {
	case "mkdir", "remove":
		if in.DestinationBytes != nil || in.Overwrite != "" {
			return result, rt.ErrInvalid
		}
	case "copy", "rename":
		if ValidateV2Path(in.DestinationBytes, false) != nil || !v2Overwrite(in.Overwrite) ||
			in.Operation == "rename" && in.Recursive {
			return result, rt.ErrInvalid
		}
	default:
		return result, rt.ErrInvalid
	}
	if err := s.startV2(); err != nil {
		return result, err
	}
	err := s.v2Commit(v2Request{Operation: in.Operation, Path: in.PathBytes, Destination: in.DestinationBytes,
		Overwrite: in.Overwrite, Recursive: in.Recursive}, &result)
	expectedPath := in.PathBytes
	if in.DestinationBytes != nil {
		expectedPath = in.DestinationBytes
	}
	if err == nil && (checkFilePath(result.FilePath) != nil || !bytes.Equal(result.PathBytes, expectedPath) ||
		result.Bytes < 0 || result.Bytes > MaxV2Bytes) {
		err = v2Uncertain(protocolError("invalid filesystem mutation receipt"))
	}
	return result, err
}

func v2Overwrite(policy string) bool {
	return policy == "reject" || policy == "replace"
}

func (s *Session) v2Commit(req v2Request, into any) error {
	if err := s.authorize(); err != nil {
		return err
	}
	sent, err := s.write(request{Method: "system_files_v2", V2: &req})
	if err != nil {
		if sent {
			return v2Uncertain(err)
		}
		return err
	}
	for {
		reply, err := s.read(frameLimit)
		if err != nil {
			return v2Uncertain(err)
		}
		if err := s.recheck(); err != nil {
			return v2Uncertain(err)
		}
		if reply.Status == "progress" {
			continue
		}
		if err := s.authorize(); err != nil {
			return v2Uncertain(err)
		}
		err = decodeV2(reply, into)
		if reply.Status == "ok" && err != nil || errors.Is(err, rt.ErrUnavailable) {
			return v2Uncertain(err)
		}
		return err
	}
}

func decodeV2(reply response, into any) error {
	switch reply.Status {
	case "ok":
		if into != nil && (reply.Data == nil || json.Unmarshal(reply.Data, into) != nil) {
			return protocolError("invalid v2 reply data")
		}
		return nil
	case "error":
		switch reply.Code {
		case "NOT_FOUND":
			return NewPathFailure("FILE_NOT_FOUND", rt.ErrNotFound, reply.Message)
		case "INVALID_REQUEST":
			return fmt.Errorf("%w: %s", rt.ErrInvalid, reply.Message)
		case "FILE_PERMISSION_DENIED":
			return NewPathFailure(reply.Code, auth.ErrForbidden, reply.Message)
		case "FILE_OUTCOME_UNKNOWN":
			return v2Uncertain(errors.New(reply.Message))
		case "FILE_CANCELLED", "FILE_NOT_DIRECTORY", "FILE_IS_DIRECTORY", "FILE_SPECIAL_TYPE", "FILE_SYMLINK",
			"FILE_HARDLINK", "FILE_MOUNTPOINT", "FILE_CROSS_DEVICE", "FILE_TOO_LARGE", "FILE_EXISTS", "FILE_CHANGED",
			"FILE_RANGE_INVALID", "FILE_IO_FAILED", "FILE_ARCHIVE_INVALID", "FILE_DIGEST_MISMATCH",
			"FILE_TYPE_CONFLICT", "FILE_NO_SPACE", "FILE_READ_ONLY", "RESOURCE_LIMIT":
			return &lifecycle.Failure{Code: reply.Code, Message: reply.Message}
		}
	}
	return protocolError("unexpected v2 response")
}

// PathFailure distinguishes Guest filesystem failures from machine lookup and authorization.
type PathFailure struct {
	Code string
	err  error
}

func NewPathFailure(code string, cause error, message string) *PathFailure {
	return &PathFailure{Code: code, err: fmt.Errorf("%w: %s", cause, message)}
}

func (e *PathFailure) Error() string { return e.err.Error() }
func (e *PathFailure) Unwrap() error { return e.err }

func PathFailureCode(err error) string {
	var pathFailure *PathFailure
	if errors.As(err, &pathFailure) {
		return pathFailure.Code
	}
	var failure *lifecycle.Failure
	if errors.As(err, &failure) && strings.HasPrefix(failure.Code, "FILE_") {
		return failure.Code
	}
	return ""
}

func v2Uncertain(err error) error {
	return fmt.Errorf("%w: Guest Agent did not confirm the filesystem effect: %v", rt.ErrUncertain, err)
}

func checkFilePath(file FilePath) error {
	if ValidateV2Path(file.PathBytes, true) != nil || !strings.HasPrefix(file.Path, "/") ||
		strings.ContainsRune(file.Path, 0) {
		return protocolError("invalid v2 path metadata")
	}
	return nil
}

func checkEntry(entry *FileEntry) error {
	if err := checkFilePath(entry.FilePath); err != nil {
		return err
	}
	if entry.Name == "" || entry.Size < 0 || entry.Mode > 0o7777 {
		return protocolError("invalid v2 entry metadata")
	}
	switch entry.Type {
	case "file", "directory", "symlink", "fifo", "socket", "character_device", "block_device", "other":
	default:
		return protocolError("invalid v2 entry type")
	}
	modified := time.Unix(entry.ModifiedUnix, 0).UTC()
	if modified.Year() >= 1 && modified.Year() <= 9999 {
		entry.ModifiedAt = &modified
	}
	entry.ModifiedUnix = 0
	return nil
}
