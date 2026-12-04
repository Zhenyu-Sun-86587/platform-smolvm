package runtime

import (
	"context"
	"encoding/json"
)

const (
	Wake                   = "wake"
	ManagedStandbyContract = "CaptureControl/1"
)

type ExecutionRef struct {
	InstanceID     string `json:"instance_id"`
	IncarnationID  string `json:"incarnation_id"`
	ExecutionEpoch int64  `json:"execution_epoch"`
}

type NativeInventory struct {
	MemoryFork   *MemoryForkObservation `json:"memory_fork,omitempty"`
	Capabilities map[string]Capability  `json:"-"`
	Execution    struct {
		ExecutionRef
		RouteID         string `json:"route_id"`
		BundleDigest    string `json:"bundle_digest"`
		Phase           string `json:"phase"`
		HostBootID      string `json:"host_boot_id"`
		PID             int    `json:"pid"`
		PIDStartTime    int64  `json:"pid_start_time"`
		LastOperationID string `json:"last_operation_id"`
	} `json:"execution"`
	Inventory struct {
		Protocol          string          `json:"protocol"`
		SourceDisposition string          `json:"source_disposition"`
		MeasuredHelper    bool            `json:"measured_helper"`
		StopBarrier       bool            `json:"stop_barrier"`
		StandbyBlocker    json.RawMessage `json:"standby_blocker"`
		Devices           []NativeDevice  `json:"devices"`
	} `json:"inventory"`
}

type NativeDevice struct {
	VirtioType        int              `json:"virtio_type"`
	Tap               *json.RawMessage `json:"tap"`
	Block             *NativeBlock     `json:"block"`
	ParkedVSockRebind bool             `json:"parked_vsock_rebind"`
}

// RootDiskBytes reports the managed root for this execution, excluding data
// volumes. A missing or ambiguous root has no observed capacity.
func (i NativeInventory) RootDiskBytes() uint64 {
	var size uint64
	for _, dev := range i.Inventory.Devices {
		if dev.VirtioType != 2 || dev.Block == nil || dev.Block.ManagedAttachment == nil {
			continue
		}
		block := dev.Block
		root := block.ManagedAttachment
		if root.Role != "root" {
			continue
		}
		if size != 0 || block.CapacityBytes == 0 || root.ExecutionEpoch <= 0 || root.ExecutionEpoch != i.Execution.ExecutionEpoch {
			return 0
		}
		size = block.CapacityBytes
	}
	return size
}

// LaunchObservation is scoped live evidence returned alongside a native
// operation. After a Worker restart the same operation may omit it.
type GuestIdentity struct {
	MachineID      string `json:"machine_id"`
	Hostname       string `json:"hostname"`
	SourceVolumeID string `json:"source_volume_id"`
	SourceHead     string `json:"source_head"`
	NextSourceHead string `json:"next_source_head"`
}

type LaunchObservation struct {
	GuestIdentity *GuestIdentity `json:"guest_identity,omitempty"`
	NativeInventory
	RuntimeCapabilities map[string]Capability `json:"runtime_capabilities,omitempty"`
	VolumeMap           map[string]string     `json:"volume_map,omitempty"`
	ProductAttachments  map[string]string     `json:"product_attachments,omitempty"`
}

func (o LaunchObservation) VerifiedInventory() NativeInventory {
	inventory := o.NativeInventory
	inventory.Capabilities = o.RuntimeCapabilities
	return inventory
}

func (i NativeInventory) ManagedStandby() bool {
	if !i.Inventory.MeasuredHelper || i.Inventory.Protocol != ManagedStandbyContract ||
		string(i.Inventory.StandbyBlocker) != "null" || i.Inventory.Devices == nil {
		return false
	}
	for _, device := range i.Inventory.Devices {
		if device.VirtioType == 1 && device.Tap == nil {
			return false
		}
	}
	return true
}

type NativeSubmission struct {
	OperationID   string           `json:"operation_id"`
	RequestDigest string           `json:"request_digest"`
	Expected      ExecutionRef     `json:"expected"`
	Kind          string           `json:"kind"`
	Parameters    NativeParameters `json:"parameters"`
}

type NativeParameters struct {
	Mode string `json:"mode,omitempty"`
}

type NativeProgress struct {
	Stage             string  `json:"stage"`
	Mode              string  `json:"mode"`
	SourceDisposition string  `json:"source_disposition"`
	LastError         *string `json:"last_error"`
}

type OperationReceipt struct {
	BootEnvironment        *BootEnvironmentProof `json:"boot_environment,omitempty"`
	OperationID            string                `json:"operation_id"`
	Kind                   string                `json:"kind"`
	RequestDigest          string                `json:"request_digest"`
	RouteID                string                `json:"route_id"`
	InstanceID             string                `json:"instance_id"`
	BundleDigest           string                `json:"bundle_digest"`
	ExpectedExecutionEpoch int64                 `json:"expected_execution_epoch"`
	ExpectedIncarnationID  *string               `json:"expected_incarnation_id"`
	Execution              *ExecutionRef         `json:"execution,omitempty"`
	LaunchObservation      *LaunchObservation    `json:"launch_observation,omitempty"`
	Native                 *NativeProgress       `json:"native,omitempty"`
	Fork                   *ForkProgress         `json:"fork,omitempty"`
	ChildReady             []ForkChildWitness    `json:"child_ready,omitempty"`
	StatePoint             *StatePointProgress   `json:"statepoint,omitempty"`
	Phase                  string                `json:"phase"`
	Decision               string                `json:"decision"`
	Revision               int64                 `json:"revision"`
}

type NativeControl interface {
	DiscoverExecution(context.Context, string) (ExecutionRef, error)
	NativeInventory(context.Context, ExecutionRef) (NativeInventory, error)
	SubmitNative(context.Context, NativeSubmission) (OperationReceipt, error)
	QueryOperation(context.Context, string) (OperationReceipt, error)
}

type NativeStopControl interface {
	NativeControl
	DiscoverLaunchBinding(context.Context, string) (LaunchBinding, error)
	NativeStopContract() bool
}

func NativePowerCapability(kind string) string {
	switch kind {
	case Standby:
		return "lifecycle.standby"
	case Wake:
		return "lifecycle.standby_wake"
	case "stop", "reboot":
		return "lifecycle.stop"
	default:
		return ""
	}
}

func NativePowerUnavailable(kind string) error {
	return &CapabilityError{Capability: NativePowerCapability(kind), Status: fullStateCapability(false)}
}
