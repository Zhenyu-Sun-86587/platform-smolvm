package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type fileV2Item struct {
	guestfiles.FilePath
	State    string `json:"state"`
	Code     string `json:"code,omitempty"`
	FileCode string `json:"file_code,omitempty"`
}

type fileV2Transfer struct {
	ID              string       `json:"id"`
	State           string       `json:"state"`
	Bytes           int64        `json:"bytes"`
	Size            *int64       `json:"size,omitempty"`
	SHA256          string       `json:"sha256,omitempty"`
	Items           []fileV2Item `json:"items,omitempty"`
	Code            string       `json:"code,omitempty"`
	FileCode        string       `json:"file_code,omitempty"`
	Message         string       `json:"message,omitempty"`
	CancelRequested bool         `json:"cancel_requested,omitempty"`
}

type fileV2TransferKey struct {
	server                      *Server
	epoch, principal, scope, id string
}

// Only active requests occupy this map. Durable receipts use the existing
// mutation ledger. Include the server instance to isolate independent stores.
var fileV2Transfers sync.Map

type fileV2RequestBody struct {
	io.ReadCloser
	controller *http.ResponseController
}

func (body fileV2RequestBody) Close() error {
	// Interrupt a client that is paused mid-request before Body.Close can
	// wait on an active Read or try to drain the remaining body.
	_ = body.controller.SetReadDeadline(time.Now())
	return body.ReadCloser.Close()
}

type fileV2ActiveTransfer struct {
	cancel     context.CancelFunc
	bytes      atomic.Int64
	cancelling atomic.Bool
}

func fileV2Scope(machine, guestGrant string) string {
	scope := "POST /v1/machines/" + url.PathEscape(machine) + "/files/v2/transfers"
	if guestGrant != "" {
		scope += "/guest-grants/" + url.PathEscape(guestGrant)
	}
	return scope
}

func (s *Server) fileV2Epoch(r *http.Request) (string, error) {
	control, err := s.DB.Control(r.Context())
	if err != nil {
		return "", err
	}
	if expected := r.Header.Get("If-Control-Epoch"); expected != "" && expected != control.ControlEpoch {
		return "", registry.ErrControlEpoch
	}
	return control.ControlEpoch, nil
}

func validFileV2TransferID(id string) bool {
	if id == "" || len(id) > 128 || id == "." || id == ".." {
		return false
	}
	return strings.IndexFunc(id, func(ch rune) bool {
		return !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' ||
			ch == '-' || ch == '_' || ch == '.' || ch == '~')
	}) == -1
}

func (s *Server) observeFileV2(w http.ResponseWriter, r *http.Request, access fileV2Authority) error {
	id := r.PathValue("transfer")
	if !validFileV2TransferID(id) {
		return registry.ErrInvalid
	}
	if err := access.check(r.Context()); err != nil {
		return err
	}
	epoch, err := s.fileV2Epoch(r)
	if err != nil {
		return err
	}
	key := fileV2TransferKey{s, epoch, access.principal.ID, fileV2Scope(r.PathValue("machine"), access.guestGrant), id}
	var raw []byte
	err = s.DB.ReadDB().QueryRowContext(r.Context(), `SELECT response_json FROM idempotency
		WHERE control_epoch=? AND principal_id=? AND scope=? AND key=? AND operation_id IS NULL`,
		key.epoch, key.principal, key.scope, key.id).Scan(&raw)
	if err != nil {
		return err
	}
	return s.writeFileV2Status(w, key, raw, r.Method == http.MethodDelete)
}

func (s *Server) writeFileV2Status(w http.ResponseWriter, key fileV2TransferKey, raw []byte, cancel bool) error {
	var result fileV2Transfer
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if result.State == "outcome_unknown" && result.Code == "" {
		if value, ok := fileV2Transfers.Load(key); ok {
			active := value.(*fileV2ActiveTransfer)
			if cancel {
				active.cancelling.Store(true)
				active.cancel()
			}
			result.State = "running"
			result.Bytes = active.bytes.Load()
			result.CancelRequested = active.cancelling.Load()
			if len(result.Items) != 0 {
				result.Items[0].State = result.State
			}
		}
	}
	return write(w, 200, result)
}

func fileV2WriteIntent(r *http.Request, archive bool) (guestfiles.V2Write, error) {
	q := r.URL.Query()
	path, err := fileV2QueryPath(q, "", archive)
	if err != nil {
		return guestfiles.V2Write{}, err
	}
	follow, err := fileV2Bool(q, "follow")
	if err != nil || archive && follow {
		return guestfiles.V2Write{}, registry.ErrInvalid
	}
	size := r.ContentLength
	if intended := r.Header.Get("X-File-Size"); intended != "" {
		size, err = fileV2Number(intended)
		if err != nil || r.ContentLength >= 0 && size != r.ContentLength {
			return guestfiles.V2Write{}, registry.ErrInvalid
		}
	}
	hash := r.Header.Get("X-Content-SHA256")
	if size < 0 || !guestfiles.ValidV2SHA256(hash) {
		return guestfiles.V2Write{}, fmt.Errorf("%w: upload requires its size and lowercase SHA-256", registry.ErrInvalid)
	}
	if size > guestfiles.MaxV2Bytes {
		return guestfiles.V2Write{}, &lifecycle.Failure{Code: "FILE_TOO_LARGE", Message: "upload exceeds the 4 GiB transfer limit"}
	}
	policy, err := fileV2Overwrite(q.Get("overwrite"))
	if err != nil {
		return guestfiles.V2Write{}, err
	}
	return guestfiles.V2Write{Path: path, Size: size, SHA256: hash, Follow: follow, Overwrite: policy, Archive: archive}, nil
}

func fileV2Overwrite(raw string) (string, error) {
	switch raw {
	case "", "reject":
		return "reject", nil
	case "replace":
		return raw, nil
	default:
		return "", registry.ErrInvalid
	}
}

func fileV2OperationIntent(r *http.Request) (out guestfiles.V2Operation, err error) {
	if err = decode(r, &out); err != nil {
		return out, err
	}
	out.PathBytes, err = fileV2InputPath(out.Path, out.PathBytes, false)
	if err != nil {
		return out, err
	}
	out.Path = ""
	switch out.Operation {
	case "mkdir", "remove":
		if out.Destination != "" || out.DestinationBytes != nil || out.Overwrite != "" {
			return out, registry.ErrInvalid
		}
	case "copy", "rename":
		if out.Operation == "rename" && out.Recursive {
			return out, registry.ErrInvalid
		}
		out.DestinationBytes, err = fileV2InputPath(out.Destination, out.DestinationBytes, false)
		if err != nil {
			return out, err
		}
		out.Destination = ""
		out.Overwrite, err = fileV2Overwrite(out.Overwrite)
	default:
		err = registry.ErrInvalid
	}
	return out, err
}

func (s *Server) mutateFileV2(w http.ResponseWriter, r *http.Request, endpoint fileV2Route, access fileV2Authority) error {
	ctx := r.Context()
	if err := access.check(ctx); err != nil {
		return err
	}
	epoch, err := s.fileV2Epoch(r)
	if err != nil {
		return err
	}
	var intent any
	var target []byte
	var effect func(*guestfiles.Session, func(int64)) (guestfiles.V2Receipt, error)
	var uploadIntent *guestfiles.V2Write
	var drop *desktopFileDrop
	desktopHeaders := r.Header.Values(desktopDropSessionHeader)
	if len(desktopHeaders) != 0 && (len(desktopHeaders) != 1 ||
		access.guestGrant != "" || endpoint.suffix == "/operations" || !computerIdentifier.MatchString(desktopHeaders[0])) {
		return registry.ErrInvalid
	}
	if endpoint.suffix == "/operations" {
		operation, err := fileV2OperationIntent(r)
		if err != nil {
			return err
		}
		intent, target = operation, operation.PathBytes
		if operation.DestinationBytes != nil {
			target = operation.DestinationBytes
		}
		effect = func(session *guestfiles.Session, _ func(int64)) (guestfiles.V2Receipt, error) {
			return session.MutateV2(operation)
		}
	} else {
		upload, err := fileV2WriteIntent(r, endpoint.suffix == "/archive")
		if err != nil {
			return err
		}
		expectedSHA256 := r.Header.Get("X-Expected-SHA256")
		if expectedSHA256 != "" && (upload.Archive || !guestfiles.ValidV2SHA256(expectedSHA256)) {
			return registry.ErrInvalid
		}
		intent, target, uploadIntent = upload, upload.Path, &upload
		if len(desktopHeaders) != 0 {
			if upload.Follow || expectedSHA256 != "" {
				return registry.ErrInvalid
			}
			upload.DesktopOwner = true
			drop = &desktopFileDrop{session: desktopHeaders[0], upload: upload}
			intent = struct {
				guestfiles.V2Write
				Session string `json:"desktop_session"`
			}{upload, drop.session}
		} else if expectedSHA256 != "" {
			intent = struct {
				guestfiles.V2Write
				ExpectedSHA256 string `json:"expected_sha256"`
			}{upload, expectedSHA256}
		}
		effect = func(session *guestfiles.Session, progress func(int64)) (guestfiles.V2Receipt, error) {
			if expectedSHA256 != "" {
				current, err := session.ReadV2(upload.Path, 0, nil, false, io.Discard)
				if err != nil {
					if guestfiles.PathFailureCode(err) == "ENOENT" || errors.Is(err, rt.ErrNotFound) {
						return guestfiles.V2Receipt{}, &lifecycle.Failure{Code: "FILE_CONFLICT", Message: "file was removed on the machine since it was loaded"}
					}
					return guestfiles.V2Receipt{}, err
				}
				if current.SHA256 != expectedSHA256 {
					return guestfiles.V2Receipt{}, &lifecycle.Failure{Code: "FILE_CONFLICT", Message: "file changed on the machine since it was loaded"}
				}
			}
			return session.WriteV2(upload, fileV2RequestBody{r.Body, http.NewResponseController(w)}, progress)
		}
	}
	env := envelope(r, access.principal, intent)
	env.Epoch = epoch
	machine := r.PathValue("machine")
	env.Scope = fileV2Scope(machine, access.guestGrant)
	if env.Key == "" {
		env.Key, err = registry.NewID("file_")
		if err != nil {
			return err
		}
	}
	if !validFileV2TransferID(env.Key) {
		return registry.ErrInvalid
	}
	if r.Header.Get("If-Match") != "" {
		env.ExpectedRevision, err = revision(r)
		if err != nil {
			return err
		}
	}
	key := fileV2TransferKey{s, env.Epoch, env.PrincipalID, env.Scope, env.Key}
	w.Header().Set("Location", fmt.Sprintf("/v1/machines/%s/files/v2/transfers/%s", url.PathEscape(machine), env.Key))
	pending := fileV2Transfer{
		ID: env.Key, State: "outcome_unknown",
		Items: []fileV2Item{{FilePath: guestfiles.FilePath{Path: strings.ToValidUTF8(string(target), "\uFFFD"), PathBytes: target}, State: "outcome_unknown"}},
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	active := &fileV2ActiveTransfer{cancel: cancel}
	defer fileV2Transfers.CompareAndDelete(key, active)
	if uploadIntent != nil {
		pending.Size = &uploadIntent.Size
		pending.SHA256 = uploadIntent.SHA256
	}

	expected := registry.Binding{MachineID: machine}
	raw, replay, err := s.DB.Mutate(ctx, env, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		expected.ID, err = checkAccessRevision(ctx, tx, machine, env.ExpectedRevision, "")
		if err != nil {
			return registry.MutationResult{}, err
		}
		err = tx.QueryRowContext(ctx, `SELECT generation,power_state,
			COALESCE(runtime_instance_object_id,''),COALESCE(incarnation_id,''),COALESCE(execution_epoch,0)
			FROM runtime_bindings WHERE id=?`, expected.ID).Scan(
			&expected.Generation, &expected.PowerState, &expected.RuntimeInstanceObjectID, &expected.IncarnationID, &expected.ExecutionEpoch)
		if err == nil && access.admit != nil {
			err = access.admit(ctx, tx)
		}
		if err == nil {
			// Register before exposing the ledger reservation to observers.
			fileV2Transfers.Store(key, active)
		}
		return registry.MutationResult{Response: lifecycle.JSON(pending)}, err
	})
	if err != nil {
		return err
	}
	if replay {
		return s.writeFileV2Status(w, key, raw, false)
	}
	receipt, effectErr := s.runFileV2(ctx, access, expected, env.Epoch, effect, active, drop)
	pending.Bytes = active.bytes.Load()
	pending.State = "completed"
	if effectErr == nil {
		pending.Bytes, pending.SHA256 = receipt.Bytes, receipt.SHA256
		pending.Items[0].FilePath = receipt.FilePath
	} else {
		pending.State, pending.Code = fileV2FinalState(effectErr)
		pending.FileCode = guestfiles.PathFailureCode(effectErr)
		pending.Message = effectErr.Error()
		if pending.Code == "FILE_TRANSFER_TIMEOUT" {
			effectErr = &lifecycle.Failure{Code: pending.Code, Message: pending.Message}
		}
	}
	pending.Items[0].State, pending.Items[0].Code = pending.State, pending.Code
	pending.Items[0].FileCode = pending.FileCode
	final, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finish()
	if err := s.DB.CompleteMutation(final, env, raw, lifecycle.JSON(pending)); err != nil {
		return rt.ErrUncertain
	}
	if effectErr != nil && pending.State != "cancelled" {
		return effectErr
	}
	return write(w, 200, pending)
}

func (s *Server) runFileV2(ctx context.Context, access fileV2Authority, expected registry.Binding, epoch string,
	effect func(*guestfiles.Session, func(int64)) (guestfiles.V2Receipt, error), active *fileV2ActiveTransfer,
	drop *desktopFileDrop) (guestfiles.V2Receipt, error) {
	var empty guestfiles.V2Receipt
	select {
	case s.uploadSlots <- struct{}{}:
		defer func() { <-s.uploadSlots }()
	default:
		return empty, &lifecycle.Failure{Code: "RESOURCE_EXHAUSTED", Message: "too many concurrent file transfers"}
	}
	var verifyDrop func(context.Context) error
	if drop != nil {
		var err error
		verifyDrop, err = s.authorizeDesktopFileDrop(ctx, access.principal, expected, drop.session)
		if err != nil {
			return empty, err
		}
	}
	check := func(ctx context.Context) error {
		if err := access.check(ctx); err != nil {
			return err
		}
		control, err := s.DB.Control(ctx)
		if err != nil {
			return err
		}
		if control.ControlEpoch != epoch {
			return registry.ErrControlEpoch
		}
		if verifyDrop != nil {
			return verifyDrop(ctx)
		}
		return nil
	}
	if err := check(ctx); err != nil {
		return empty, err
	}
	binding, release, err := access.access(ctx)
	if err != nil {
		return empty, err
	}
	defer release()
	if binding.ID != expected.ID || binding.Generation != expected.Generation ||
		expected.PowerState == registry.PowerRunning && binding.ExecutionRef() != expected.ExecutionRef() {
		return empty, registry.ErrGeneration
	}
	if drop != nil {
		if binding.ExecutionRef() != expected.ExecutionRef() {
			return empty, registry.ErrGeneration
		}
		if err := s.checkDesktopDropTarget(ctx, binding, drop.upload); err != nil {
			return empty, err
		}
	}
	session, err := s.openFileV2(ctx, binding, check)
	if err != nil {
		return empty, err
	}
	defer session.Close()
	return effect(session, active.bytes.Store)
}

func fileV2FinalState(err error) (string, string) {
	var failure *lifecycle.Failure
	var capability *rt.CapabilityError
	switch {
	case errors.Is(err, rt.ErrUncertain):
		return "outcome_unknown", "OUTCOME_UNKNOWN"
	case errors.Is(err, context.Canceled):
		return "cancelled", "FILE_CANCELLED"
	case errors.Is(err, context.DeadlineExceeded):
		return "failed", "FILE_TRANSFER_TIMEOUT"
	case errors.Is(err, registry.ErrGeneration):
		return "failed", "GENERATION_CONFLICT"
	case errors.Is(err, registry.ErrControlEpoch):
		return "failed", "CONTROL_EPOCH_CHANGED"
	case errors.Is(err, auth.ErrUnauthenticated), errors.Is(err, registry.ErrUnauthorized):
		return "failed", "UNAUTHENTICATED"
	case errors.Is(err, auth.ErrForbidden):
		return "failed", "PERMISSION_DENIED"
	case errors.Is(err, rt.ErrNotFound), errors.Is(err, registry.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		return "failed", "NOT_FOUND"
	case errors.Is(err, rt.ErrInvalid), errors.Is(err, registry.ErrInvalid):
		return "failed", "INVALID_ARGUMENT"
	case errors.As(err, &failure):
		if failure.Code == "FILE_CANCELLED" {
			return "cancelled", failure.Code
		}
		return "failed", failure.Code
	case errors.As(err, &capability):
		return "failed", "CAPABILITY_UNSUPPORTED"
	case errors.Is(err, rt.ErrUnavailable):
		return "failed", "RUNTIME_UNAVAILABLE"
	default:
		return "failed", "FILE_TRANSFER_FAILED"
	}
}
