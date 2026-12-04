package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/internal/storage"
)

type snapshotTransferRequest struct {
	ID       string `json:"snapshot_id"`
	Revision int64  `json:"snapshot_revision"`
}

func (s *Server) snapshotTransferAcceptance(kind, direction string, request snapshotTransferRequest) registry.AcceptRequest {
	return registry.AcceptRequest{Kind: kind, Heavy: true, OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
		if s.Snapshots.ArchiveProvider == nil {
			return &lifecycle.Failure{Code: "ARCHIVE_NOT_CONFIGURED", Message: "snapshot archive storage is unavailable"}
		}
		return snapshots.ReserveTransfer(ctx, tx, op.ID, request.ID, direction, request.Revision)
	}}
}

func (s *Server) snapshotArchiveRoutes() {
	for direction, kind := range map[string]string{"archive": registry.SnapshotArchive, "unarchive": registry.SnapshotUnarchive} {
		s.Extra[kind] = s.transferSnapshot
		s.route("POST /v1/snapshots/{snap}/"+direction, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			if err := p.Authorize(auth.ActionManage, ""); err != nil {
				return err
			}
			expected, err := revision(r)
			if err != nil {
				return err
			}
			var body struct{}
			if err := decode(r, &body); err != nil {
				return err
			}
			request := snapshotTransferRequest{r.PathValue("snap"), expected}
			req := s.snapshotTransferAcceptance(kind, direction, request)
			reserve := req.OnAccepted
			req.OnAccepted = func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
				item, err := snapshots.Get(ctx, tx, request.ID)
				if err != nil {
					return err
				}
				if err := s.authorizeSnapshot(p, item, auth.ActionManage); err != nil {
					return err
				}
				return reserve(ctx, tx, op)
			}
			return s.accept(w, r, p, request, req)
		})
	}
	s.route("GET /v1/operations/{op}/snapshot-transfer", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionRead, ""); err != nil {
			return err
		}
		attempt, err := s.Snapshots.Transfer(r.Context(), r.PathValue("op"))
		if err != nil {
			return err
		}
		item, err := s.Snapshots.Get(r.Context(), attempt.SnapshotID)
		if err != nil {
			return err
		}
		if err := s.authorizeSnapshot(p, item, auth.ActionRead); err != nil {
			return err
		}
		return write(w, http.StatusOK, attempt)
	})
}

type archivedRestore struct{ item snapshots.Snapshot }

func (e *archivedRestore) Error() string { return snapshots.ErrSnapshotRemote.Error() }

type restoreRetrieval struct {
	*lifecycle.Failure
	SnapshotID, OperationID, Retry string
}

func (e *restoreRetrieval) Unwrap() error { return e.Failure }

func (s *Server) startRestoreRetrieval(r *http.Request, p auth.Principal, restoreErr error) error {
	var archived *archivedRestore
	if !errors.As(restoreErr, &archived) {
		return restoreErr
	}
	ctx, id := r.Context(), archived.item.ID
	request := snapshotTransferRequest{id, archived.item.Revision}
	req := s.snapshotTransferAcceptance(registry.SnapshotUnarchive, "unarchive", request)
	req.PrincipalID, req.CredentialID = p.ID, p.CredentialID
	req.Epoch, req.Key = r.Header.Get("If-Control-Epoch"), r.Header.Get("Idempotency-Key")
	// Keep the optional retrieval separate from the subsequent restore and
	// from an explicitly submitted transfer.
	req.Scope = "POST /v1/restores/retrieve/" + url.PathEscape(id)
	req.IdempotencyOrganizationID = p.OrganizationID
	req.Request = lifecycle.JSON(request)
	op, _, err := s.DB.Accept(ctx, req)
	if errors.Is(err, registry.ErrOperationActive) || errors.Is(err, registry.ErrRevision) {
		transfer, transferErr := s.Snapshots.ActiveUnarchive(ctx, id)
		if transferErr == nil {
			op, err = s.DB.GetOperation(ctx, transfer.ID)
		} else if errors.Is(transferErr, sql.ErrNoRows) {
			current, readErr := s.Snapshots.Get(ctx, id)
			if readErr != nil {
				return readErr
			}
			if current.RequireLocal() == nil {
				return &restoreRetrieval{&lifecycle.Failure{Code: "SNAPSHOT_RETRIEVED", Message: "The snapshot is ready. Retry creation from the same version."},
					id, current.TransferAttemptID, "after_precondition"}
			}
		} else {
			return transferErr
		}
	}
	if err != nil {
		return err
	}
	if op.State == registry.Failed || op.State == registry.Cancelled || op.State == registry.RecoveryRequired {
		return &restoreRetrieval{&lifecycle.Failure{Code: "SNAPSHOT_RETRIEVAL_FAILED", Message: "Snapshot retrieval did not complete. Inspect the operation before retrying."},
			id, op.ID, "poll_operation"}
	}
	if op.State == registry.Succeeded {
		return &restoreRetrieval{&lifecycle.Failure{Code: "SNAPSHOT_RETRIEVED", Message: "The snapshot is ready. Retry creation from the same version."},
			id, op.ID, "after_precondition"}
	}
	return &restoreRetrieval{&lifecycle.Failure{Code: "SNAPSHOT_RETRIEVING", Message: "The snapshot is being retrieved. Wait for the operation, then retry creation from the same version."},
		id, op.ID, "poll_operation"}
}

func (s *Server) transferSnapshot(ctx context.Context, j *lifecycle.Job) error {
	catalog := s.Snapshots
	attempt, err := catalog.Transfer(ctx, j.Op.ID)
	if err != nil {
		return err
	}
	item, err := catalog.Get(ctx, attempt.SnapshotID)
	if err != nil {
		return err
	}
	if attempt.State == "queued" || attempt.State == "running" {
		if err := j.StageApply(ctx, attempt.Direction+"_transferring", "", func(ctx context.Context, tx *sql.Tx) error {
			return snapshots.StartTransfer(ctx, tx, attempt)
		}); err != nil {
			return err
		}
		var commit storage.Commit
		err = s.WithOperationRevision(ctx, j.Op.ID, j.Op.Version, func(call context.Context) error {
			var err error
			commit, err = s.copySnapshotClosure(call, item, attempt)
			return err
		})
		if ctx.Err() != nil || errors.Is(err, registry.ErrRevision) || errors.Is(err, registry.ErrOperationState) {
			return err
		}
		if err != nil {
			code := transferFailure(err)
			if err := j.StageApply(ctx, "releasing_failed_transfer", "", func(ctx context.Context, tx *sql.Tx) error {
				return snapshots.MarkTransferForCleanup(ctx, tx, attempt.ID, "aborting", code)
			}); err != nil {
				return err
			}
			attempt.State, attempt.ErrorCode = "aborting", code
		} else {
			if err := j.StageApply(ctx, attempt.Direction+"_committed", "", func(ctx context.Context, tx *sql.Tx) error {
				return snapshots.CommitTransfer(ctx, tx, item, attempt, commit)
			}); err != nil {
				return err
			}
			item, err = catalog.Get(ctx, attempt.SnapshotID)
			if err != nil {
				return err
			}
			attempt.State = "committed"
		}
	}
	if err := s.releaseSnapshotTransferPin(ctx, item, attempt); err != nil {
		return err
	}
	return s.settleSnapshotTransfer(ctx, j, item, attempt)
}

func (s *Server) settleSnapshotTransfer(ctx context.Context, j *lifecycle.Job, item snapshots.Snapshot, attempt snapshots.Transfer) error {
	finish := func(state string) func(context.Context, *sql.Tx) error {
		return func(ctx context.Context, tx *sql.Tx) error {
			return snapshots.FinishTransfer(ctx, tx, attempt.ID, state, attempt.ErrorCode)
		}
	}
	switch attempt.State {
	case "aborting":
		fault := map[string]string{"code": attempt.ErrorCode, "message": transferMessages[attempt.ErrorCode]}
		return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone, Error: lifecycle.JSON(fault), Apply: finish("failed")})
	case "cancelling":
		_, err := s.DB.Transition(ctx, j.Op.ID, registry.TransitionRequest{
			State: registry.Cancelled, Stage: "completed", Effect: registry.EffectNone, ExpectedVersion: j.Op.Version, Apply: finish("cancelled"),
		})
		return err
	case "committed":
		if err := s.Snapshots.EvictCommittedLocal(item, attempt); err != nil {
			return err
		}
		result := struct {
			SnapshotID        string     `json:"snapshot_id"`
			Residency         string     `json:"residency"`
			RemoteCommittedAt *time.Time `json:"remote_committed_at"`
			TransferAttemptID string     `json:"transfer_attempt_id"`
			storage.Ref
		}{item.ID, item.Residency, item.RemoteCommittedAt, attempt.ID, item.Ref}
		return j.Done(ctx, registry.TransitionRequest{Effect: registry.EffectApplied, Result: lifecycle.JSON(result), Apply: finish("succeeded")})
	default:
		return registry.ErrOperationState
	}
}

func (s *Server) copySnapshotClosure(ctx context.Context, item snapshots.Snapshot, attempt snapshots.Transfer) (storage.Commit, error) {
	catalog := s.Snapshots
	progress := catalog.TransferProgress(ctx, attempt)
	if catalog.ArchiveProvider == nil {
		return storage.Commit{}, errArchiveNotConfigured
	}
	if attempt.Direction == "archive" {
		if item.VM == nil {
			return catalog.ArchivePortable(ctx, item, progress)
		}
		return s.archiveNativeSnapshot(ctx, item, attempt, progress)
	}
	if item.RemoteCommittedAt == nil {
		return storage.Commit{}, storage.ErrMissing
	}
	commit := storage.Commit{Ref: item.Ref, RemoteCommittedAt: *item.RemoteCommittedAt}
	if item.VM == nil {
		return commit, catalog.EnsurePortableLocal(ctx, item, filepath.Join(catalog.Root, item.ID), progress)
	}
	if item.BundleDigest != item.VM.RuntimeBundleID || item.ReaderID != item.VM.StateReaderID {
		return storage.Commit{}, storage.ErrIncompatible
	}
	if _, err := s.StatePointStorageWorker(ctx, item); err != nil {
		return storage.Commit{}, err
	}
	// Native captures remain pinned on their original Worker. This publishes
	// a checked management copy, preserving that Worker catalog and route.
	destination := catalog.NativeArchivePath(item.ID)
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return storage.Commit{}, err
	}
	_, err := catalog.ArchiveProvider.EnsureLocal(ctx, item.Ref, destination, nil, progress)
	return commit, err
}

func (s *Server) nativeSnapshotBackup(ctx context.Context, item snapshots.Snapshot) (workerclient.BackupControl, error) {
	worker, err := s.StatePointStorageWorker(ctx, item)
	if err != nil {
		return nil, err
	}
	backup, ok := worker.(workerclient.BackupControl)
	if !ok {
		return nil, rt.ErrUnsupported
	}
	return backup, nil
}

func snapshotBackupID(item snapshots.Snapshot, attempt snapshots.Transfer) string {
	return fmt.Sprintf("archive-%s-%d-%s", attempt.ID, attempt.Attempt,
		nodeproto.BackupSuffix(item.VM.RuntimeInstanceID, item.VM.RuntimeBundleID))
}

func (s *Server) archiveNativeSnapshot(ctx context.Context, item snapshots.Snapshot, attempt snapshots.Transfer, progress storage.Progress) (storage.Commit, error) {
	backup, err := s.nativeSnapshotBackup(ctx, item)
	if err != nil {
		return storage.Commit{}, err
	}
	vm := item.VM
	var bundleManifest string
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT manifest_json FROM runtime_bundles WHERE id=?", vm.RuntimeBundleID).Scan(&bundleManifest); err != nil {
		return storage.Commit{}, err
	}
	selection := workerclient.BackupSelection{
		ID: snapshotBackupID(item, attempt), Reader: vm.StateReaderID,
		Captures:       []workerclient.BackupCapture{{CaptureID: vm.RuntimeCaptureID, OperationID: vm.OperationID, ManifestDigest: item.Hash}},
		BundleManifest: json.RawMessage(bundleManifest),
	}
	pin, err := storage.PinClosure(ctx, backup, selection, vm.RuntimeBundleID)
	if err != nil {
		return storage.Commit{}, err
	}
	return s.Snapshots.ArchiveProvider.UploadClosure(ctx, pin.Manifest, pin, progress)
}

func (s *Server) releaseSnapshotTransferPin(ctx context.Context, item snapshots.Snapshot, attempt snapshots.Transfer) error {
	if item.VM == nil || attempt.Direction != "archive" {
		return nil
	}
	backup, err := s.nativeSnapshotBackup(ctx, item)
	if err != nil {
		if attempt.State != "committed" && (errors.Is(err, sql.ErrNoRows) || errors.Is(err, registry.ErrNotFound) || errors.Is(err, rt.ErrUnsupported)) {
			return nil
		}
		return err
	}
	release, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = backup.ReleaseBackup(release, snapshotBackupID(item, attempt))
	var fault *workerclient.Fault
	if errors.Is(err, rt.ErrNotFound) || errors.As(err, &fault) && fault.Code == "E_NOT_FOUND" {
		return nil
	}
	return err
}

var errArchiveNotConfigured = errors.New("snapshot archive storage is unavailable")

var transferMessages = map[string]string{
	"ARCHIVE_NOT_CONFIGURED":      "snapshot archive storage is unavailable",
	"CLOSURE_MISSING":             "a required closure member is missing",
	"CLOSURE_DIGEST_MISMATCH":     "a closure member differs from its required length or digest",
	"CLOSURE_CONFLICT":            "a verified copy conflicts with the requested closure",
	"CLOSURE_READER_INCOMPATIBLE": "the original Snapshot reader or Bundle is unavailable",
	"CLOSURE_INVALID":             "the closure manifest is invalid",
	"ARCHIVE_TRANSFER_FAILED":     "the closure transfer could not be completed",
}

func transferFailure(err error) string {
	switch {
	case errors.Is(err, errArchiveNotConfigured):
		return "ARCHIVE_NOT_CONFIGURED"
	case errors.Is(err, storage.ErrMissing), errors.Is(err, os.ErrNotExist), errors.Is(err, rt.ErrNotFound):
		return "CLOSURE_MISSING"
	case errors.Is(err, storage.ErrDigest):
		return "CLOSURE_DIGEST_MISMATCH"
	case errors.Is(err, storage.ErrConflict):
		return "CLOSURE_CONFLICT"
	case errors.Is(err, storage.ErrIncompatible), errors.Is(err, rt.ErrUnsupported):
		return "CLOSURE_READER_INCOMPATIBLE"
	case errors.Is(err, storage.ErrInvalid):
		return "CLOSURE_INVALID"
	}
	var fault *workerclient.Fault
	if errors.As(err, &fault) {
		switch fault.Code {
		case "E_NOT_FOUND":
			return "CLOSURE_MISSING"
		case "E_STATEPOINT_CORRUPT":
			return "CLOSURE_DIGEST_MISMATCH"
		case "E_IDEMPOTENCY_CONFLICT":
			return "CLOSURE_CONFLICT"
		case "E_CAPABILITY_UNSUPPORTED", "E_BUNDLE_UNAVAILABLE":
			return "CLOSURE_READER_INCOMPATIBLE"
		}
	}
	return "ARCHIVE_TRANSFER_FAILED"
}
