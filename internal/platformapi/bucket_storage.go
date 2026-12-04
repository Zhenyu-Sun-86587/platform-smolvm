package platformapi

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

const bucketStoragePath = "/v1/machines/{machine}/storage"

type bucketStorageCommand struct {
	Backend            string `json:"backend,omitempty"`
	Sync               bool   `json:"sync,omitempty"`
	ExpectedGeneration int64  `json:"expected_generation"`
}

func bucketStorageUnavailable() error {
	return &rt.CapabilityError{Capability: "bucket_storage", Status: rt.Capability{
		Status: "unsupported", ReasonCode: "ONLINE_BUCKET_STORAGE_UNAVAILABLE",
		Message: "This Worker does not advertise an online Bucket Storage backend.",
	}}
}

func (s *Server) bucketStorageRoutes() {
	s.Extra[rt.BucketStorageOperation] = s.driveBucketStorage
	s.route("GET "+bucketStoragePath, s.readMachineBucketStorage)
	s.route("PUT "+bucketStoragePath, s.configureMachineBucketStorage)
}

func (s *Server) readMachineBucketStorage(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	ctx := r.Context()
	current, err := s.DB.GetMachine(ctx, machine)
	if err != nil {
		return err
	}
	if current.DeletedAt != nil {
		return registry.ErrNotFound
	}
	status := rt.BucketStorageStatus{Backend: "file", Status: "local", Durability: "local"}
	var supported bool
	if current.CurrentBinding != nil {
		binding := *current.CurrentBinding
		observed, err := s.readBucketWorker(ctx, binding)
		switch {
		case err == nil:
			status, supported = observed, true
		default:
			previous, _, readErr := readBucketObservation(ctx, s.DB.ReadDB(), binding.ID)
			if readErr != nil {
				return readErr
			}
			if previous.Backend != "" {
				status = previous
				status.Status, status.Durability, status.Unsynced = "unavailable", "unknown", true
				supported = !bucketUnsupported(err)
			} else if !bucketUnsupported(err) {
				return err
			}
		}
	}
	return write(w, http.StatusOK, struct {
		rt.BucketStorageStatus
		BucketSupported bool `json:"bucket_supported"`
	}{status, supported})
}

func (s *Server) readBucketWorker(ctx context.Context, binding registry.Binding) (rt.BucketStorageStatus, error) {
	control, err := s.bucketStorageControl(binding)
	if err != nil {
		return rt.BucketStorageStatus{}, err
	}
	expected := binding.ExecutionRef()
	if binding.PowerState == registry.PowerStopped {
		expected.IncarnationID = ""
	}
	at := time.Now()
	observed, err := control.BucketStatus(ctx, expected)
	if err != nil {
		return observed, err
	}
	if !validBucketStorageStatus(observed) {
		return observed, rt.ErrUnavailable
	}
	return s.rememberBucketObservation(ctx, binding, at, observed)
}

func (s *Server) configureMachineBucketStorage(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return err
	}
	var command bucketStorageCommand
	if err := decode(r, &command); err != nil {
		return err
	}
	if command.ExpectedGeneration < 1 || command.Sync && command.Backend != "" ||
		!command.Sync && command.Backend != "file" && command.Backend != "bucket" {
		return registry.ErrInvalid
	}
	if _, err := revision(r); err != nil {
		return err
	}
	ctx := r.Context()
	current, err := s.DB.GetMachine(ctx, machine)
	if err != nil {
		return err
	}
	env := envelope(r, p, command)
	var replay bool
	err = s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM idempotency WHERE control_epoch=? AND
		principal_id=? AND scope=? AND key=?)`, env.Epoch, env.PrincipalID, env.StorageScope(), env.Key).Scan(&replay)
	if err != nil {
		return err
	}
	if !replay {
		if current.CurrentBinding == nil || current.DeletedAt != nil {
			return bucketStorageUnavailable()
		}
		if current.CurrentBinding.PowerState != registry.PowerRunning {
			return &lifecycle.Failure{Code: "BUCKET_STORAGE_REQUIRES_RUNNING", Message: "Online storage changes require a running machine."}
		}
		observed, err := s.readBucketWorker(ctx, *current.CurrentBinding)
		if bucketUnsupported(err) {
			return bucketStorageUnavailable()
		}
		if err != nil {
			return err
		}
		if command.Sync && observed.Backend != "bucket" {
			return &lifecycle.Failure{Code: "BUCKET_STORAGE_REQUIRES_BUCKET", Message: "Remote sync requires Bucket Storage."}
		}
	}
	return s.accept(w, r, p, command, registry.AcceptRequest{
		Kind: rt.BucketStorageOperation, MachineID: machine, ExpectedGeneration: command.ExpectedGeneration, Heavy: true,
		AdmitRuntime: func(route rt.BundleRoute, _ string) error {
			_, err := s.bucketStorageControl(registry.Binding{WorkerID: route.WorkerID, RuntimeInstanceID: route.InstanceID,
				RuntimeBundleID: route.BundleID, LocalInstanceID: route.LocalInstanceID})
			return err
		},
		OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			if current.CurrentBinding == nil || current.CurrentBinding.BundleRoute().Legacy() {
				return bucketStorageUnavailable()
			}
			if op.BindingID != current.CurrentBinding.ID || op.BindingGeneration != current.BindingGeneration {
				return registry.ErrGeneration
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO machine_bucket_attempts(operation_id,execution_json) VALUES(?,?)",
				op.ID, lifecycle.JSON(current.CurrentBinding.ExecutionRef()))
			return err
		},
	})
}

func (s *Server) bucketStorageControl(binding registry.Binding) (rt.BucketStorage, error) {
	if binding.BundleRoute().Legacy() {
		return nil, bucketStorageUnavailable()
	}
	adapter, err := s.ForBinding(binding)
	if err != nil {
		return nil, err
	}
	control, ok := adapter.(rt.BucketStorage)
	if !ok {
		return nil, bucketStorageUnavailable()
	}
	return control, nil
}

func bucketUnsupported(err error) bool {
	var capability *rt.CapabilityError
	return errors.Is(err, rt.ErrUnsupported) ||
		errors.As(err, &capability) && capability.Status.Status == "unsupported"
}

func validBucketStorageStatus(status rt.BucketStorageStatus) bool {
	if status.Backend != "file" && status.Backend != "bucket" {
		return false
	}
	switch status.Status {
	case "local":
		if status.Backend != "file" || status.Unsynced {
			return false
		}
	case "unsynced":
		if status.Backend != "bucket" || !status.Unsynced {
			return false
		}
	case "ready":
		if status.Unsynced {
			return false
		}
	case "pending", "failed":
		if status.AttemptID == "" {
			return false
		}
	default:
		return false
	}
	committed := status.LastRemoteCommit != nil && !status.LastRemoteCommit.IsZero() && validBucketDigest(status.ClosureDigest)
	if (status.LastRemoteCommit != nil || status.ClosureDigest != "") && !committed {
		return false
	}
	if ref := status.RemoteRef; ref != nil {
		if !committed || ref.ClosureDigest != status.ClosureDigest || !validBucketDigest(ref.BundleDigest) ||
			ref.ReaderID == "" || len(ref.DiskGenerations) == 0 {
			return false
		}
		seen := make(map[string]bool, len(ref.DiskGenerations))
		for _, id := range ref.DiskGenerations {
			if id == "" || seen[id] {
				return false
			}
			seen[id] = true
		}
	}
	switch status.Durability {
	case "local_fsync":
		return true
	case "remote_committed":
		return committed && !status.Unsynced
	default:
		return false
	}
}

func validBucketDigest(digest string) bool {
	raw, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(raw) != 64 || strings.ToLower(raw) != raw {
		return false
	}
	_, err := hex.DecodeString(raw)
	return err == nil
}

func (s *Server) driveBucketStorage(ctx context.Context, j *lifecycle.Job) error {
	var command bucketStorageCommand
	if err := json.Unmarshal(j.Op.Request, &command); err != nil {
		return err
	}
	control, err := s.bucketStorageControl(j.Binding)
	if err != nil {
		if bucketUnsupported(err) && j.Op.State == registry.Queued {
			return failStorageOperation(ctx, j, "ONLINE_BUCKET_STORAGE_UNAVAILABLE", bucketStorageUnavailable().Error(), nil)
		}
		return err
	}
	var raw []byte
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT execution_json FROM machine_bucket_attempts WHERE operation_id=?", j.Op.ID).Scan(&raw); err != nil {
		return err
	}
	var expected rt.ExecutionRef
	if err := json.Unmarshal(raw, &expected); err != nil {
		return err
	}
	if j.Op.State == registry.Queued {
		if expected != j.Binding.ExecutionRef() || j.Binding.PowerState != registry.PowerRunning {
			return failStorageOperation(ctx, j, "EXECUTION_EPOCH_CHANGED", "The storage attempt lost its original running execution.", nil)
		}
		if err := j.DispatchStorage(ctx, "bucket_storage_dispatched"); err != nil {
			return err
		}
	}
	at := time.Now()
	// A replay uses the original execution even when the Worker already
	// recorded a valid result and the platform missed the reply.
	status, err := control.BucketConfigure(ctx, rt.BucketStorageRequest{
		Expected: expected, InstanceID: expected.InstanceID,
		Backend: command.Backend, Sync: command.Sync, AttemptID: j.Op.ID,
	})
	if bucketUnsupported(err) {
		return failStorageOperation(ctx, j, "ONLINE_BUCKET_STORAGE_UNAVAILABLE", bucketStorageUnavailable().Error(), nil)
	}
	if err != nil {
		return err
	}
	if !validBucketStorageStatus(status) || status.AttemptID != j.Op.ID {
		return rt.ErrUnavailable
	}
	status, err = s.rememberBucketObservation(ctx, j.Binding, at, status)
	if err != nil {
		return err
	}
	switch status.Status {
	case "failed":
		return failStorageOperation(ctx, j, "BUCKET_STORAGE_FAILED", "Worker retained the current storage backend.", lifecycle.JSON(status))
	case "pending":
		return j.ObserveBucketStorage(ctx, status)
	case "ready":
		if status.Unsynced || command.Backend != "" && status.Backend != command.Backend ||
			(status.Backend == "bucket" || command.Sync) && status.Durability != "remote_committed" {
			return rt.ErrUnavailable
		}
		return j.Done(ctx, registry.TransitionRequest{Effect: registry.EffectApplied, Result: lifecycle.JSON(status)})
	default:
		return rt.ErrUnavailable
	}
}
