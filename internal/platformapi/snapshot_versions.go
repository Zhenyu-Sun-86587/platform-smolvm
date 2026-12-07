package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

func (s *Server) snapshotVersionRoutes() {
	s.route("GET /v1/snapshot-names/{name}/versions", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionRead, ""); err != nil {
			return err
		}
		result, err := s.Snapshots.ListVersions(r.Context(), p.OrganizationID, p.ID, r.PathValue("name"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, result)
	})
	s.route("POST /v1/snapshot-names/{name}/current", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionManage, ""); err != nil {
			return err
		}
		expected, err := revision(r)
		if err != nil {
			return err
		}
		var req struct {
			Version string `json:"snapshot_version"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return s.mutate(w, r, p, req, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			result, err := snapshots.Promote(ctx, tx, p.OrganizationID, p.ID, r.PathValue("name"), req.Version, expected)
			return registry.MutationResult{Response: lifecycle.JSON(result)}, snapshotUseError(err)
		})
	})
}

// Named versions and imported artifacts carry their own organization and reader.
func (s *Server) authorizeSnapshot(p auth.Principal, item snapshots.Snapshot, action string) error {
	if item.OrganizationID == "" {
		if item.MachineID == "" {
			return registry.ErrNotFound
		}
		return p.Authorize(action, item.MachineID)
	}
	if item.OrganizationID != p.OrganizationID || (!item.Shared && (p.OrganizationKey || item.CapturedBy != p.ID)) {
		return registry.ErrNotFound
	}
	if p.Scope.MachineID != "" || len(p.Scope.MachineIDs) != 0 {
		if item.MachineID == "" {
			return registry.ErrNotFound
		}
		return p.Authorize(action, item.MachineID)
	}
	return p.Authorize(action, "")
}

func snapshotUseError(err error) error {
	if err == snapshots.ErrSnapshotRemote {
		return &lifecycle.Failure{Code: "SNAPSHOT_ARCHIVED", Message: "unarchive this Snapshot version before using it"}
	}
	return err
}

func managedAutomationPolicyMismatch() error {
	return &lifecycle.Failure{Code: "MANAGED_AUTOMATION_POLICY_MISMATCH", Message: "the selected Snapshot version was saved without managed Automations"}
}

func (s *Server) prepareVersionRestore(ctx context.Context, p auth.Principal, v copyRequest, item snapshots.Snapshot) (registry.SnapshotRestore, error) {
	resolved := registry.SnapshotRestore{Kind: "restore"}
	if err := s.authorizeSnapshot(p, item, auth.ActionManage); err != nil {
		return resolved, err
	}
	if item.Checkpoint {
		return resolved, &lifecycle.Failure{Code: "CHECKPOINT_REQUIRES_SOURCE", Message: "A checkpoint can only rewind the machine that created it."}
	}
	localErr := item.RequireLocal()
	if localErr != nil && !errors.Is(localErr, snapshots.ErrSnapshotRemote) {
		return resolved, localErr
	}
	if v.RequireCaptureMode == snapshots.CaptureVM && item.VM == nil {
		return resolved, &lifecycle.Failure{Code: "CAPTURE_MODE_CONFLICT", Message: "this action requires a full VM state point"}
	}
	if v.includesAutomations() && !item.ManagedAutomations {
		return resolved, managedAutomationPolicyMismatch()
	}
	if item.ManagedAutomations && item.CapturedAutomations == nil {
		return resolved, &lifecycle.Failure{Code: "MANAGED_AUTOMATION_CAPTURE_UNVERIFIED", Message: "the selected Snapshot version lacks a verified Automation count"}
	}
	if item.VM == nil {
		if v.VolumeRestorePolicy != "" || v.NetworkMode != "" {
			return resolved, registry.ErrInvalid
		}
		if item.Content != "clean" {
			return resolved, registry.ErrConflict
		}
		var manifest snapshots.Manifest
		if err := json.Unmarshal(item.Manifest, &manifest); err != nil {
			return resolved, err
		}
		resolved.TemplateID = manifest.TemplateID
		targetEnvironment := manifest.Environment
		if manifest.Product != nil {
			if err := manifest.Product.Validate(); err != nil {
				return resolved, machineSpecError(err)
			}
		}
		base := struct {
			Product      *registry.MachineSpecCapture `json:"product_spec_capture,omitempty"`
			DefaultHTTPS *registry.DefaultHTTPSPolicy `json:"default_https_policy,omitempty"`
			Environment  *environment.Configuration   `json:"environment,omitempty"`
		}{Product: manifest.Product, DefaultHTTPS: manifest.DefaultHTTPS}
		if len(v.Spec) != 0 {
			base.Environment = manifest.Environment
		}
		merged, err := s.mergeRestoreMachineSpec(ctx, p, v, manifest.TemplateID, lifecycle.JSON(base), false)
		if err != nil {
			return resolved, err
		}
		resolved.MachineSpec = merged
		var target struct {
			Product *registry.MachineSpecCapture `json:"product_spec_capture"`
		}
		if err := json.Unmarshal(merged, &target); err != nil {
			return resolved, err
		}
		if v.Isolated != nil && *v.Isolated || target.Product != nil && target.Product.Spec.Isolated != nil && *target.Product.Spec.Isolated {
			return resolved, &lifecycle.Failure{Code: "ISOLATION_REQUIRES_VM_RESTORE", Message: "use a full VM snapshot to restore an isolated machine"}
		}
		if len(v.Spec) != 0 {
			targetEnvironment, err = environment.FromSpec(merged)
			if err != nil {
				return resolved, err
			}
		}
		if err := s.validateCapturedSpecEnvironment(ctx, p, targetEnvironment); err != nil {
			return resolved, err
		}
	} else {
		if !validChildName(v.Name) || v.Disposition != "" || v.OldStatePolicy != "" ||
			v.VolumeRestorePolicy != "" && v.VolumeRestorePolicy != rt.RestoreExact && v.VolumeRestorePolicy != rt.RestoreCloneConflicts ||
			v.NetworkMode != "" && v.NetworkMode != "snapshot" {
			return resolved, registry.ErrInvalid
		}
		if v.VolumeRestorePolicy == "" {
			v.VolumeRestorePolicy = rt.RestoreCloneConflicts
		}
		route := registry.Binding{WorkerID: item.VM.WorkerID, LocalInstanceID: item.VM.LocalInstanceID,
			RuntimeInstanceID: item.VM.RuntimeInstanceID, RuntimeBundleID: item.VM.RuntimeBundleID}
		if err := s.requireStatePointProfile(ctx, route, rt.VMRestore); err != nil {
			return resolved, err
		}
		if item.CapturedBy != "" && item.CapturedBy != p.ID {
			summary := snapshots.SummarizeCapture(item)
			for _, disk := range summary.Disks {
				if disk.Role == "data" {
					return resolved, &lifecycle.Failure{
						Code:    "SHARED_VOLUME_SNAPSHOT_RESTORE_UNSUPPORTED",
						Message: "shared VM snapshots with attached volumes can only be restored by the volume owner",
					}
				}
			}
		}
		template, spec, err := s.vmRestoreConfiguration(ctx, item)
		if err != nil {
			return resolved, err
		}
		spec, err = s.mergeRestoreMachineSpec(ctx, p, v, template, spec, true)
		if err != nil {
			return resolved, err
		}
		capturedEnvironment, err := environment.FromSpec(spec)
		if err != nil {
			return resolved, err
		}
		if err := s.validateCapturedSpecEnvironment(ctx, p, capturedEnvironment); err != nil {
			return resolved, err
		}
		resolved.Kind, resolved.TemplateID, resolved.MachineSpec = rt.VMRestore, template, spec
		resolved.RuntimeInstanceID, resolved.DesiredPower = item.VM.RuntimeInstanceID, "running"
		resolved.DefaultIdlePolicy = lifecycle.JSON(lifecycle.IdlePolicy{Enabled: false})
	}
	v.SnapshotID, v.ManagedAutomations = item.ID, &item.ManagedAutomations
	if localErr != nil {
		return resolved, &archivedRestore{item}
	}
	resolved.Request = lifecycle.JSON(v)
	return resolved, nil
}
