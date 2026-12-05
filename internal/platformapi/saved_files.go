package platformapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

const savedFileViewLifetime = 24 * time.Hour

type savedFileCapture struct {
	id, operation, snapshot, instance, digest string
	route                                     rt.BundleRoute
	sourceBundle                              string
	capturedAt                                int64
}

func savedFileUnavailable() error {
	return &rt.CapabilityError{Capability: "saved_file_view", Status: rt.Capability{
		Status: "unsupported", ReasonCode: "SAVED_FILE_VIEW_UNSUPPORTED",
		Message: "This machine does not have a readable saved file capture.",
	}}
}

func (s *Server) serveSavedFileV2(w http.ResponseWriter, r *http.Request, endpoint fileV2Route, authority fileV2Authority) error {
	if endpoint.mutation || endpoint.method == http.MethodDelete {
		return &lifecycle.Failure{Code: "FILE_READ_ONLY", Message: "A saved file view is read-only."}
	}
	if s.Engine == nil || authority.check == nil || endpoint.suffix == "/transfers/{transfer}" {
		return savedFileUnavailable()
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	if err := authority.check(ctx); err != nil {
		return err
	}
	go watchSavedFileAuthority(ctx, cancel, authority.check)
	machine := r.PathValue("machine")
	item, reader, view, err := s.openSavedFileView(ctx, machine, r.URL.Query(), authority.principal, endpoint.suffix == "/list")
	if err != nil {
		return err
	}
	if endpoint.suffix == "/capabilities" {
		return write(w, http.StatusOK, guestfiles.V2Capabilities{
			Version: 2, Operations: []string{"list", "stat", "exists", "realpath", "read", "archive"},
			MaxDownloadBytes: guestfiles.MaxV2Bytes,
		})
	}
	session := savedFileSession{ctx: ctx, check: authority.check, reader: reader, capture: item, view: view}
	return serveFileV2Session(w, r.WithContext(ctx), endpoint.suffix, session)
}

func watchSavedFileAuthority(ctx context.Context, cancel context.CancelCauseFunc, check func(context.Context) error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := check(ctx); err != nil {
				cancel(err)
				return
			}
		}
	}
}

func (s *Server) openSavedFileView(ctx context.Context, machine string, q url.Values, principal auth.Principal, persist bool) (savedFileCapture, rt.SavedFileReader, guestfiles.FileView, error) {
	var capture savedFileCapture
	var view guestfiles.FileView
	observed, err := s.DB.GetMachine(ctx, machine)
	if err != nil {
		return capture, nil, view, err
	}
	if observed.DeletedAt != nil {
		return capture, nil, view, registry.ErrNotFound
	}
	organization, viewer := principal.OrganizationID, principal.ID
	if principal.OrganizationKey {
		viewer = ""
	}
	if organization == "" {
		owner, err := s.DB.MachineOwnership(ctx, machine)
		if err != nil {
			return capture, nil, view, err
		}
		organization, viewer = owner.OrganizationID, ""
	}
	view.SourceKind, view.ReadOnly = "saved_filesystem", true
	now := time.Now()
	if q.Has("view_id") {
		view.ViewID = q.Get("view_id")
		if view.ViewID == "" || len(view.ViewID) > 128 || q.Has("snapshot_id") || q.Has("snapshot_name") {
			return capture, nil, view, registry.ErrInvalid
		}
		var raw []byte
		err = s.DB.ReadDB().QueryRowContext(ctx, `SELECT capture_id,source_operation_id,COALESCE(snapshot_id,''),runtime_object_id,
			manifest_digest,captured_at,scope_json,worker_id,runtime_instance_id,runtime_bundle_id,local_instance_id
			FROM saved_file_views WHERE id=? AND machine_id=? AND expires_at>?`,
			view.ViewID, machine, now.UnixMilli()).Scan(&capture.id, &capture.operation, &capture.snapshot, &capture.instance,
			&capture.digest, &capture.capturedAt, &raw, &capture.route.WorkerID, &capture.route.InstanceID, &capture.route.BundleID, &capture.route.LocalInstanceID)
		if err == nil {
			err = json.Unmarshal(raw, &view)
			view.ViewID = q.Get("view_id")
		}
	} else {
		if q.Get("cursor") != "" {
			return capture, nil, view, registry.ErrInvalid
		}
		capture, err = s.selectSavedFileCapture(ctx, machine, organization, viewer, q)
		if errors.Is(err, sql.ErrNoRows) && !q.Has("snapshot_id") && !q.Has("snapshot_name") {
			err = savedFileUnavailable()
		}
	}
	if err != nil {
		return capture, nil, view, err
	}
	if capture.snapshot != "" && q.Has("view_id") {
		item, err := s.Snapshots.Get(ctx, capture.snapshot)
		if err != nil {
			return capture, nil, view, err
		}
		if item.OrganizationID != "" && (item.OrganizationID != organization || !item.Shared && item.CapturedBy != viewer) {
			return capture, nil, view, registry.ErrNotFound
		}
	}
	if capture.instance == "" || capture.route.InstanceID == "" || capture.route.BundleID == "" {
		return capture, nil, view, savedFileUnavailable()
	}
	installed, err := s.DB.GetRuntimeRoute(ctx, capture.route.InstanceID)
	if err != nil {
		return capture, nil, view, err
	}
	if installed.Owner() != capture.route.Owner() || installed.LocalID() != capture.route.LocalID() {
		return capture, nil, view, savedFileUnavailable()
	}
	if installed.BundleID != capture.route.BundleID {
		capture.sourceBundle = capture.route.BundleID
	}
	adapter, err := s.ForBinding(registry.Binding{
		WorkerID: installed.WorkerID, RuntimeInstanceID: installed.InstanceID,
		RuntimeBundleID: installed.BundleID, LocalInstanceID: installed.LocalInstanceID,
	})
	if err != nil {
		return capture, nil, view, err
	}
	reader, ok := adapter.(rt.SavedFileReader)
	if !ok {
		return capture, nil, view, savedFileUnavailable()
	}
	view.CaptureID = capture.id
	view.CapturedAt = time.UnixMilli(capture.capturedAt).UTC()
	if view.ViewID != "" {
		return capture, reader, view, nil
	}
	scope, err := reader.ReadSavedFiles(ctx, capture.request("scope"), io.Discard)
	if err != nil {
		return capture, nil, view, savedFileError(err)
	}
	if len(scope.Scope) == 0 || scope.CaptureID != capture.id {
		return capture, nil, view, savedFileUnavailable()
	}
	view.Scope, view.Mounts = scope.Scope, scope.Mounts
	if !persist {
		return capture, reader, view, nil
	}
	view.ViewID, err = registry.NewID("fview_")
	if err != nil {
		return capture, nil, view, err
	}
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return capture, nil, view, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM saved_file_views WHERE expires_at<=?", now.UnixMilli()); err != nil {
		return capture, nil, view, err
	}
	// Keep the selected immutable version available until this view expires.
	// The insert, state check, and pin trigger serialize with snapshot deletion.
	created, err := tx.ExecContext(ctx, `INSERT INTO saved_file_views
		(id,machine_id,snapshot_id,worker_id,runtime_instance_id,runtime_bundle_id,local_instance_id,capture_id,
			source_operation_id,runtime_object_id,manifest_digest,captured_at,scope_json,opened_at,expires_at)
		SELECT ?,?,NULLIF(?,''),?,?,?,?,?,?,?,?,?,?,?,?
		WHERE ?='' OR EXISTS(SELECT 1 FROM snapshots sn WHERE sn.id=? AND sn.state='ready'
			AND NOT EXISTS(SELECT 1 FROM snapshot_storage ss WHERE ss.snapshot_id=sn.id AND ss.residency='remote'))`,
		view.ViewID, machine, capture.snapshot, capture.route.WorkerID, capture.route.InstanceID,
		capture.route.BundleID, capture.route.LocalInstanceID, capture.id, capture.operation, capture.instance,
		capture.digest, capture.capturedAt, lifecycle.JSON(view), now.UnixMilli(), now.Add(savedFileViewLifetime).UnixMilli(), capture.snapshot, capture.snapshot)
	if err != nil {
		return capture, nil, view, err
	}
	if count, err := created.RowsAffected(); err != nil || count != 1 {
		if err == nil {
			err = registry.ErrConflict
		}
		return capture, nil, view, err
	}
	return capture, reader, view, tx.Commit()
}

func (s *Server) selectSavedFileCapture(ctx context.Context, machine, organization, viewer string, q url.Values) (savedFileCapture, error) {
	var capture savedFileCapture
	selector := ""
	var args []any
	switch {
	case q.Has("snapshot_id") && q.Has("snapshot_name"):
		return capture, registry.ErrInvalid
	case q.Has("snapshot_id"):
		if !snapshots.ValidName(q.Get("snapshot_id")) {
			return capture, registry.ErrInvalid
		}
		selector, args = " AND sn.id=?", []any{q.Get("snapshot_id")}
	case q.Has("snapshot_name"):
		name, version, err := snapshots.SnapshotSelector(q.Get("snapshot_name"), "", "")
		if err != nil {
			return capture, err
		}
		if version == "" {
			selector, args = " AND EXISTS(SELECT 1 FROM snapshot_names n WHERE n.organization_id=? AND n.name=? AND n.ready_snapshot_id=sn.id)", []any{organization, name}
		} else {
			selector, args = " AND sn.id=? AND EXISTS(SELECT 1 FROM snapshot_version_saves v WHERE v.snapshot_id=sn.id AND v.organization_id=? AND v.name=?)", []any{version, organization, name}
		}
	}
	// The dispatch object is preferred to the binding's current observation.
	// In particular, a stopped capture no longer has an active incarnation.
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT r.capture_id,r.operation_id,COALESCE(sn.id,''),
		COALESCE(json_extract(o.dispatch_json,'$.statepoint.expected.instance_id'),b.runtime_instance_object_id),
		r.manifest_digest,COALESCE(sn.created_at,o.updated_at),o.worker_id,r.runtime_instance_id,r.runtime_bundle_id,i.local_instance_id
		FROM managed_statepoint_receipts r JOIN runtime_bindings b ON b.id=r.binding_id
		JOIN operations o ON o.id=r.operation_id
		JOIN runtime_instances i ON i.id=r.runtime_instance_id
		LEFT JOIN vm_snapshot_provenance v ON v.runtime_instance_id=r.runtime_instance_id AND v.runtime_capture_id=r.capture_id
		LEFT JOIN snapshots sn ON sn.id=v.snapshot_id
		LEFT JOIN snapshot_version_saves sv ON sv.snapshot_id=sn.id
		WHERE (sv.snapshot_id IS NULL OR (sv.organization_id=? AND (sv.shared=1 OR sv.captured_by=?))) AND b.machine_id=? AND (r.purpose='hibernate' OR sn.state='ready')
		AND NOT EXISTS(SELECT 1 FROM snapshot_storage ss WHERE ss.snapshot_id=sn.id AND ss.residency='remote')`+selector+
		" ORDER BY COALESCE(sn.created_at,o.updated_at) DESC, r.capture_id DESC LIMIT 1", append([]any{organization, viewer, machine}, args...)...).
		Scan(&capture.id, &capture.operation, &capture.snapshot, &capture.instance, &capture.digest, &capture.capturedAt,
			&capture.route.WorkerID, &capture.route.InstanceID, &capture.route.BundleID, &capture.route.LocalInstanceID)
	return capture, err
}

func (c savedFileCapture) request(operation string) rt.SavedFileRequest {
	return rt.SavedFileRequest{CaptureID: c.id, ManifestDigest: c.digest, Operation: operation,
		SourceOperationID: c.operation, SourceBundle: c.sourceBundle, InstanceID: c.instance}
}

type savedFileSession struct {
	ctx     context.Context
	check   func(context.Context) error
	reader  rt.SavedFileReader
	capture savedFileCapture
	view    guestfiles.FileView
}

func savedFileError(err error) error {
	if errors.Is(err, rt.ErrUnsupported) {
		return savedFileUnavailable()
	}
	var upstream *rt.Error
	if errors.As(err, &upstream) {
		switch upstream.Code {
		case "FILE_NOT_FOUND":
			return guestfiles.NewPathFailure(upstream.Code, rt.ErrNotFound, upstream.Message)
		case "RESOURCE_LIMIT":
			return &rt.Error{Code: upstream.Code, Message: upstream.Message, Status: http.StatusTooManyRequests}
		case "SAVED_FILE_UNAVAILABLE", "FILE_TYPE", "FILE_TOO_LARGE":
			return &lifecycle.Failure{Code: upstream.Code, Message: upstream.Message}
		case "FILE_RANGE":
			return &lifecycle.Failure{Code: "FILE_RANGE_INVALID", Message: upstream.Message}
		}
	}
	return err
}

func (s savedFileSession) call(req rt.SavedFileRequest, out io.Writer) (rt.SavedFileResult, error) {
	result, err := s.reader.ReadSavedFiles(s.ctx, req, out)
	if cause := context.Cause(s.ctx); cause != nil {
		return result, cause
	}
	if err == nil && result.CaptureID != req.CaptureID {
		err = rt.ErrUnavailable
	}
	if err == nil {
		err = s.check(s.ctx)
	}
	return result, savedFileError(err)
}

func (s savedFileSession) ListV2(target []byte, limit int, cursor []byte) (guestfiles.FilePage, error) {
	var page guestfiles.FilePage
	if cursor != nil && (guestfiles.ValidateV2Path(cursor, false) != nil || path.Dir(string(cursor)) != string(target)) {
		return page, registry.ErrInvalid
	}
	req := s.capture.request("list")
	req.Path, req.Limit, req.Cursor = target, limit, cursor
	result, err := s.call(req, io.Discard)
	if err != nil {
		return page, err
	}
	if len(result.Items) > limit {
		return page, rt.ErrUnavailable
	}
	page = guestfiles.FilePage{Items: make([]guestfiles.FileEntry, 0, len(result.Items)), NextCursor: result.NextCursor, View: &s.view}
	last := cursor
	for _, item := range result.Items {
		entry, err := savedFileEntry(item)
		if err != nil || path.Dir(string(entry.PathBytes)) != string(target) || bytes.Compare(entry.PathBytes, last) <= 0 {
			return guestfiles.FilePage{}, rt.ErrUnavailable
		}
		page.Items = append(page.Items, entry)
		last = entry.PathBytes
	}
	if page.NextCursor != nil && (len(page.Items) == 0 || !bytes.Equal(page.NextCursor, last)) {
		return guestfiles.FilePage{}, rt.ErrUnavailable
	}
	return page, nil
}

func savedFileEntry(item rt.SavedFileEntry) (guestfiles.FileEntry, error) {
	if guestfiles.ValidateV2Path(item.PathBytes, true) != nil || item.Name == "" || !strings.HasPrefix(item.Path, "/") || item.Size < 0 || item.Mode > 0o7777 {
		return guestfiles.FileEntry{}, rt.ErrUnavailable
	}
	switch item.Type {
	case "file", "directory", "symlink", "fifo", "socket", "character_device", "block_device", "other":
	default:
		return guestfiles.FileEntry{}, rt.ErrUnavailable
	}
	entry := guestfiles.FileEntry{FilePath: guestfiles.FilePath{Path: item.Path, PathBytes: item.PathBytes},
		Name: item.Name, Type: item.Type, Size: item.Size, Mode: item.Mode}
	modified := time.Unix(item.ModifiedUnix, 0).UTC()
	if modified.Year() >= 1 && modified.Year() <= 9999 {
		entry.ModifiedAt = &modified
	}
	return entry, nil
}

func (s savedFileSession) StatV2(target []byte, follow bool) (guestfiles.FileEntry, error) {
	req := s.capture.request("stat")
	req.Path, req.Follow = target, follow
	result, err := s.call(req, io.Discard)
	if err != nil {
		return guestfiles.FileEntry{}, err
	}
	if result.Entry == nil || !bytes.Equal(target, result.Entry.PathBytes) {
		return guestfiles.FileEntry{}, rt.ErrUnavailable
	}
	return savedFileEntry(*result.Entry)
}

func (s savedFileSession) RealpathV2(target []byte) (guestfiles.FilePath, error) {
	req := s.capture.request("realpath")
	req.Path = target
	result, err := s.call(req, io.Discard)
	if err != nil {
		return guestfiles.FilePath{}, err
	}
	if guestfiles.ValidateV2Path(result.PathBytes, true) != nil {
		return guestfiles.FilePath{}, rt.ErrUnavailable
	}
	return guestfiles.FilePath{Path: result.Path, PathBytes: result.PathBytes}, nil
}

func (s savedFileSession) ReadV2(target []byte, offset int64, length *int64, archive bool, out io.Writer) (guestfiles.V2Receipt, error) {
	req := s.capture.request("read")
	if archive {
		if offset != 0 || length != nil {
			return guestfiles.V2Receipt{}, registry.ErrInvalid
		}
		req.Operation = "archive"
	}
	req.Path, req.Offset, req.Length = target, offset, length
	bound := int64(guestfiles.MaxV2Bytes)
	if length != nil {
		bound = min(bound, *length)
	}
	var written int64
	hash := sha256.New()
	result, err := s.call(req, savedFileWriter(func(chunk []byte) (int, error) {
		if cause := context.Cause(s.ctx); cause != nil {
			return 0, cause
		}
		if int64(len(chunk)) > bound-written {
			return 0, &lifecycle.Failure{Code: "FILE_TOO_LARGE", Message: "Saved file download exceeded its range or byte limit."}
		}
		n, err := out.Write(chunk)
		written += int64(n)
		_, _ = hash.Write(chunk[:n])
		return n, err
	}))
	if err != nil {
		return guestfiles.V2Receipt{}, err
	}
	if result.Bytes != written || result.SHA256 != hex.EncodeToString(hash.Sum(nil)) {
		return guestfiles.V2Receipt{}, rt.ErrUnavailable
	}
	return guestfiles.V2Receipt{Bytes: written, SHA256: result.SHA256}, nil
}

type savedFileWriter func([]byte) (int, error)

func (w savedFileWriter) Write(data []byte) (int, error) { return w(data) }
