package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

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
	s.route("GET "+bucketStoragePath, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize(auth.ActionRead, machine); err != nil {
			return err
		}
		current, err := s.DB.GetMachine(r.Context(), machine)
		if err != nil {
			return err
		}
		if current.DeletedAt != nil {
			return registry.ErrNotFound
		}
		status := rt.BucketStorageStatus{Backend: "file", Status: "local", Durability: "local"}
		supported := false
		if current.CurrentBinding != nil {
			control, err := s.bucketStorageControl(*current.CurrentBinding)
			if err == nil {
				observed, err := control.BucketStatus(r.Context(), current.CurrentBinding.ExecutionRef())
				if err == nil {
					if !validBucketStorageStatus(observed) {
						return rt.ErrUnavailable
					}
					status, supported = observed, true
				} else if !errors.Is(err, rt.ErrUnsupported) {
					return err
				}
			} else {
				var capability *rt.CapabilityError
				if !errors.As(err, &capability) {
					return err
				}
			}
		}
		return write(w, http.StatusOK, struct {
			rt.BucketStorageStatus
			BucketSupported bool `json:"bucket_supported"`
		}{status, supported})
	})
	s.route("PUT "+bucketStoragePath, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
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
		current, err := s.DB.GetMachine(r.Context(), machine)
		if err != nil {
			return err
		}
		return s.accept(w, r, p, command, registry.AcceptRequest{
			Kind: rt.BucketStorageOperation, MachineID: machine, ExpectedGeneration: command.ExpectedGeneration, Heavy: true,
			AdmitRuntime: func(route rt.BundleRoute, _ string) error {
				control, err := s.bucketStorageControl(registry.Binding{WorkerID: route.WorkerID, RuntimeInstanceID: route.InstanceID,
					RuntimeBundleID: route.BundleID, LocalInstanceID: route.LocalInstanceID})
				if err != nil {
					return err
				}
				if control == nil {
					return bucketStorageUnavailable()
				}
				return nil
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
	})
}

func (s *Server) bucketStorageControl(binding registry.Binding) (rt.BucketStorage, error) {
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

func validBucketStorageStatus(status rt.BucketStorageStatus) bool {
	if (status.Backend != "file" && status.Backend != "bucket") || status.Status == "" || status.Durability == "" {
		return false
	}
	// A Worker can report an unsynced bucket alongside its previous commit.
	return status.Durability != "remote_committed" || status.LastRemoteCommit != nil && status.ClosureDigest != ""
}

func (s *Server) driveBucketStorage(ctx context.Context, j *lifecycle.Job) error {
	var command bucketStorageCommand
	if err := json.Unmarshal(j.Op.Request, &command); err != nil {
		return err
	}
	control, err := s.bucketStorageControl(j.Binding)
	if err != nil {
		var capability *rt.CapabilityError
		if errors.As(err, &capability) {
			return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone,
				Error: lifecycle.JSON(map[string]string{"code": capability.Status.ReasonCode, "message": capability.Error()})})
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
		if expected != j.Binding.ExecutionRef() {
			return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone,
				Error: lifecycle.JSON(map[string]string{"code": "EXECUTION_EPOCH_CHANGED", "message": "The storage attempt lost its original execution."})})
		}
		if err := j.Stage(ctx, "bucket_storage_dispatched", ""); err != nil {
			return err
		}
	}
	// A replay uses the original execution even if the Worker finished the
	// switch and advanced it before the control plane observed the receipt.
	status, err := control.BucketConfigure(ctx, rt.BucketStorageRequest{
		Expected: expected, InstanceID: expected.InstanceID,
		Backend: command.Backend, Sync: command.Sync, AttemptID: j.Op.ID,
	})
	if errors.Is(err, rt.ErrUnsupported) {
		return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone,
			Error: lifecycle.JSON(map[string]string{"code": "ONLINE_BUCKET_STORAGE_UNAVAILABLE", "message": bucketStorageUnavailable().Error()})})
	}
	if err != nil {
		return err
	}
	if !validBucketStorageStatus(status) || status.AttemptID != j.Op.ID {
		return rt.ErrUnavailable
	}
	if status.Status == "failed" {
		return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone, Result: lifecycle.JSON(status),
			Error: lifecycle.JSON(map[string]string{"code": "BUCKET_STORAGE_FAILED", "message": "Worker retained the current storage backend."})})
	}
	if status.Unsynced || status.Status == "pending" {
		return rt.ErrUnavailable
	}
	if command.Backend != "" && status.Backend != command.Backend || (status.Backend == "bucket" || command.Sync) && status.Durability != "remote_committed" {
		return rt.ErrUnavailable
	}
	return j.Done(ctx, registry.TransitionRequest{Effect: registry.EffectApplied, Result: lifecycle.JSON(status)})
}
