package runtime

import "context"

const VMSnapshotDelete = "vm_snapshot_delete"

type VolumeRestorePolicy string

const (
	RestoreExact          VolumeRestorePolicy = "exact"
	RestoreCloneConflicts VolumeRestorePolicy = "clone_conflicts"
)

func ManagedStatePoint(kind string) bool {
	switch kind {
	case VMSnapshot, Hibernate, VMRestore, VMRollback:
		return true
	default:
		return false
	}
}

type StatePointSubmission struct {
	OperationID   string               `json:"operation_id"`
	RequestDigest string               `json:"request_digest"`
	Expected      LaunchBinding        `json:"expected"`
	Kind          string               `json:"kind"`
	Parameters    StatePointParameters `json:"parameters"`
}

type StatePointParameters struct {
	Name          string              `json:"name,omitempty"`
	Hostname      string              `json:"hostname,omitempty"`
	CaptureID     string              `json:"capture_id"`
	Mode          VolumeRestorePolicy `json:"mode,omitempty"`
	NetworkPolicy *NetworkPolicy      `json:"network_policy,omitempty"`
}

type StatePointProgress struct {
	Stage                     string            `json:"stage"`
	Phase                     string            `json:"phase,omitempty"`
	CaptureID                 string            `json:"capture_id"`
	RepresentationID          string            `json:"representation_id,omitempty"`
	ManifestDigest            string            `json:"manifest_digest,omitempty"`
	TargetOperationID         string            `json:"target_operation_id,omitempty"`
	StoppedExecution          *ExecutionRef     `json:"stopped_execution,omitempty"`
	OriginalSourceDisposition string            `json:"original_source_disposition,omitempty"`
	SourceReleased            bool              `json:"source_released,omitempty"`
	VolumeMap                 map[string]string `json:"volume_map,omitempty"`
	ProductAttachments        map[string]string `json:"product_attachments,omitempty"`
	ActivationDecision        string            `json:"activation_decision,omitempty"`
	ErrorCode                 string            `json:"error_code,omitempty"`
	Error                     string            `json:"error,omitempty"`
}

type StatePointControl interface {
	NativeControl
	DiscoverLaunchBinding(context.Context, string) (LaunchBinding, error)
	StatePointCapability(context.Context, string) (Capability, error)
	SubmitStatePoint(context.Context, StatePointSubmission) (OperationReceipt, error)
}

func ProjectStatePointCapabilities(ctx context.Context, adapter Adapter, dst map[string]Capability) {
	kinds := []string{VMSnapshot, Hibernate, VMRestore, VMRollback}
	if control, ok := adapter.(interface {
		StatePointControl
		StatePointCapabilities(context.Context, map[string]Capability, ...string) error
	}); ok {
		_ = control.StatePointCapabilities(ctx, dst, kinds...)
	} else if control, ok := adapter.(StatePointControl); ok {
		// Enrolled Nodes expose one capability per v1 RPC.
		for _, kind := range kinds {
			if capability, err := control.StatePointCapability(ctx, kind); err == nil {
				dst[FullStateOperationCapability(kind)] = capability
			}
		}
	}
}
