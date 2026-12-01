package runtime

import (
	"context"
	"math"
)

const NativeForkProfile = "managed-parked-v1"
const KernelCowProfile = "kernel_cow_anon_v1"
const KernelCowLaunchCapability = "boot.kernel_cow_ram"

type MemoryForkObservation struct {
	Profile            string `json:"profile"`
	KernelCowSupported bool   `json:"kernel_cow_supported"`
	NativeSupported    bool   `json:"native_supported"`
	UnavailableReason  string `json:"unavailable_reason,omitempty"`
}

func ValidMemoryForkBackend(value string) bool {
	return value == "" || value == "native" || value == "kernel_cow" || value == "auto"
}

// Select before requesting a capture. Older verified Workers have a single Native path.
func (m *MemoryForkObservation) Select(request string) (string, error) {
	if !ValidMemoryForkBackend(request) {
		return "", ErrInvalid
	}
	if m == nil {
		if request != "kernel_cow" {
			return "native", nil
		}
	} else {
		if (request == "kernel_cow" || request == "auto") && m.Profile == KernelCowProfile && m.KernelCowSupported {
			return "kernel_cow", nil
		}
		if request != "kernel_cow" && m.Profile == "native" && m.NativeSupported {
			return "native", nil
		}
	}
	reason := "MEMORY_FORK_BACKEND_UNAVAILABLE"
	if m != nil && m.UnavailableReason != "" {
		reason = m.UnavailableReason
	}
	return "", &CapabilityError{Capability: "state.memory_fork", Status: Capability{Status: "unsupported", ReasonCode: reason}}
}

const MaxForkChildren = 32
const ForkAllOrReject = "all_or_reject"
const ForkBestEffort = "best_effort"

func ForkAdmission(value string) string {
	if value == "" {
		return ForkAllOrReject
	}
	return value
}

func IsNativeFork(kind string) bool {
	return kind == IndependentFork || kind == ForkBatch
}

type ForkSubmission struct {
	OperationID   string       `json:"operation_id"`
	RequestDigest string       `json:"request_digest"`
	Expected      ExecutionRef `json:"expected"`
	Kind          string       `json:"kind"`
	Parameters    struct {
		MemoryForkBackend string   `json:"memory_fork_backend,omitempty"`
		Children          []string `json:"children"`
		Admission         string   `json:"admission,omitempty"`
	} `json:"parameters"`
}

type ForkProgress struct {
	RequestedMemoryForkBackend string             `json:"requested_memory_fork_backend,omitempty"`
	SelectedMemoryForkBackend  string             `json:"selected_memory_fork_backend,omitempty"`
	MemoryForkProfile          string             `json:"memory_fork_profile,omitempty"`
	Stage                      string             `json:"stage"`
	CaptureID                  string             `json:"capture_id"`
	OriginalSourceDisposition  string             `json:"original_source_disposition"`
	SourceReleased             bool               `json:"source_released"`
	Admission                  string             `json:"admission,omitempty"`
	Children                   []ForkChildReceipt `json:"children"`
	Outcome                    string             `json:"outcome"`
	Error                      *string            `json:"error"`
	VolumeMap                  map[string]string  `json:"volume_map,omitempty"`
	ProductAttachments         map[string]string  `json:"product_attachments,omitempty"`
}

type ForkChildReceipt struct {
	Name               string  `json:"name"`
	InstanceID         string  `json:"instance_id"`
	OperationID        string  `json:"operation_id"`
	Phase              string  `json:"phase"`
	IncarnationID      *string `json:"incarnation_id"`
	ExecutionEpoch     int64   `json:"execution_epoch"`
	Attempt            int64   `json:"attempt"`
	Cancelled          bool    `json:"cancelled"`
	AdmissionError     string  `json:"admission_error,omitempty"`
	HasProductVolumes  bool    `json:"has_product_volumes,omitempty"`
	ActivationDecision string  `json:"activation_decision,omitempty"`
}

type ForkEvidenceQuery struct {
	GuestIdentity bool   `json:"guest_identity,omitempty"`
	OperationID   string `json:"operation_id"`
	Revision      int64  `json:"revision"`
	After         int    `json:"after"`
}

type ForkChildWitness struct {
	Ordinal     int               `json:"ordinal"`
	OperationID string            `json:"operation_id"`
	Observation LaunchObservation `json:"observation"`
}

type ForkEvidencePage struct {
	OperationID   string             `json:"operation_id"`
	RequestDigest string             `json:"request_digest"`
	InstanceID    string             `json:"instance_id"`
	BundleDigest  string             `json:"bundle_digest"`
	Revision      int64              `json:"revision"`
	Next          int                `json:"next"`
	Children      []ForkChildWitness `json:"children"`
}

type ForkEvidenceControl interface {
	ForkEvidence(context.Context, ForkEvidenceQuery) (ForkEvidencePage, error)
}

type ForkControl struct {
	RequestDigest    string       `json:"request_digest"`
	Expected         ExecutionRef `json:"expected"`
	ExpectedRevision int64        `json:"expected_revision"`
}

type ForkRetryControl interface {
	RetryFork(context.Context, string, ForkControl) (OperationReceipt, error)
}

type ForkCancelControl interface {
	CancelFork(context.Context, string, ForkControl) (OperationReceipt, error)
}

type NativeForkControl interface {
	NativeControl
	SubmitFork(context.Context, ForkSubmission) (OperationReceipt, error)
}

type NativeBlock struct {
	CapacityBytes     uint64 `json:"capacity_bytes"`
	ReadOnly          bool   `json:"read_only"`
	ManagedAttachment *struct {
		AttachmentID   string `json:"attachment_id"`
		DeviceID       string `json:"device_id"`
		Role           string `json:"role"`
		VolumeID       string `json:"volume_id"`
		GenerationID   string `json:"generation_id"`
		WritableHeadID string `json:"writable_head_id"`
		GrantID        string `json:"grant_id"`
		ExecutionEpoch int64  `json:"execution_epoch"`
	} `json:"managed_attachment"`
}

// ForkDiskEvidence compares independent writers without relying on a live source.
type ForkDiskEvidence struct {
	DeviceID       string `json:"device_id"`
	Role           string `json:"role"`
	VolumeID       string `json:"volume_id"`
	WritableHeadID string `json:"writable_head_id,omitempty"`
	ReadOnly       bool   `json:"read_only"`
}

func (i NativeInventory) ForkDisks() []ForkDiskEvidence {
	var disks []ForkDiskEvidence
	devices := map[string]bool{}
	for _, device := range i.Inventory.Devices {
		if device.VirtioType != 2 {
			continue
		}
		block := device.Block
		if block == nil || block.ManagedAttachment == nil {
			return nil
		}
		a := block.ManagedAttachment
		if a.AttachmentID == "" || a.DeviceID == "" || devices[a.DeviceID] || a.Role == "" || a.VolumeID == "" || a.GenerationID == "" ||
			a.ExecutionEpoch != i.Execution.ExecutionEpoch || block.ReadOnly != (a.WritableHeadID == "" && a.GrantID == "") ||
			(!block.ReadOnly && (a.WritableHeadID == "" || a.GrantID == "")) {
			return nil
		}
		devices[a.DeviceID] = true
		disks = append(disks, ForkDiskEvidence{a.DeviceID, a.Role, a.VolumeID, a.WritableHeadID, block.ReadOnly})
	}
	return disks
}

// ForkStorageEvidence records the nominal writable device capacity of one
// exact live managed execution. Read-only backing is shared by native Fork.
type ForkStorageEvidence struct {
	Execution     ExecutionRef `json:"execution"`
	HostBootID    string       `json:"host_boot_id"`
	WritableBytes int64        `json:"writable_bytes"`
}

func (i NativeInventory) ForkStorage() *ForkStorageEvidence {
	if i.Execution.HostBootID == "" || len(i.ForkDisks()) == 0 {
		return nil
	}
	var writable uint64
	for _, dev := range i.Inventory.Devices {
		if dev.VirtioType != 2 {
			continue
		}
		block := dev.Block
		if block.CapacityBytes == 0 {
			return nil
		}
		if !block.ReadOnly {
			if block.CapacityBytes > math.MaxInt64-writable {
				return nil
			}
			writable += block.CapacityBytes
		}
	}
	if writable == 0 {
		return nil
	}
	return &ForkStorageEvidence{Execution: i.Execution.ExecutionRef, HostBootID: i.Execution.HostBootID, WritableBytes: int64(writable)}
}

func VerifiedForkProfile(c Capability) bool {
	return c.Status == "supported" && c.Supported && c.ContractVersion == 1 && c.VerifiedProfile == NativeForkProfile
}

func (i NativeInventory) ForkEligible(kind string) bool {
	for _, device := range i.Inventory.Devices {
		if device.VirtioType == 19 && !device.ParkedVSockRebind {
			return false
		}
	}
	return VerifiedForkProfile(i.Capabilities[FullStateOperationCapability(kind)]) && i.ManagedStandby() &&
		(i.Inventory.SourceDisposition == "RUNNING" || i.Inventory.SourceDisposition == "STANDBY") && len(i.ForkDisks()) > 0
}
