package nodeproto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"strings"

	"sandbox-platform/internal/placement"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

const Version = "NodeGateway/1"
const Prefix = "/node/v1"

const (
	HandshakePath         = Prefix + "/handshake"
	ReconcileKnownPath    = Prefix + "/reconcile-known"
	HealthPath            = Prefix + "/runtime/health"
	ReadyPath             = Prefix + "/runtime/ready"
	ObservePath           = Prefix + "/runtime/observe"
	CapacityPath          = Prefix + "/runtime/capacity"
	DiscoverExecutionPath = Prefix + "/execution/discover"
	DiscoverBindingPath   = Prefix + "/binding/discover"
	InventoryPath         = Prefix + "/execution/inventory"
	QueryOperationPath    = Prefix + "/operations/query"
	WaitOperationPath     = Prefix + "/operations/wait"
	SubmitLaunchPath      = Prefix + "/operations/launch"
	SubmitPowerPath       = Prefix + "/operations/power"
	SubmitStatePointPath  = Prefix + "/operations/statepoint"
	SubmitForkPath        = Prefix + "/operations/fork"
	RetryForkPath         = Prefix + "/operations/fork/retry"
	CancelForkPath        = Prefix + "/operations/fork/cancel"
	BootCapabilityPath    = Prefix + "/capabilities/system-launch"
	StatePointCapPath     = Prefix + "/capabilities/statepoint"
	GuestPingPath         = Prefix + "/guest/ping"
	GuestCapabilitiesPath = Prefix + "/guest/capabilities"
	GuestExecPath         = Prefix + "/guest/exec"
	GuestUploadPath       = Prefix + "/guest/upload"
	ServiceStreamPath     = Prefix + "/streams/service"
)

const (
	CodeInvalid       = "INVALID_REQUEST"
	CodeAuthority     = "AUTHORITY_MISMATCH"
	CodeRoute         = "ROUTE_MISMATCH"
	CodeConflict      = "IDEMPOTENCY_CONFLICT"
	CodeUnknown       = "OUTCOME_UNKNOWN"
	CodeUnavailable   = "NODE_UNAVAILABLE"
	CodeUnsupported   = "NOT_SUPPORTED"
	CodeNotFound      = "NOT_FOUND"
	CodeBusy          = "NODE_BUSY"
	CodeForbidden     = "FORBIDDEN"
	CodeNativeRefused = "NATIVE_REFUSED"
)

const (
	ControlRequestLimit = 1 << 20
	ControlReplyLimit   = 4 << 20
	ControlSlots        = 32
	GuestSlots          = 8
	StreamSlots         = 32
	StreamPerExecution  = 4
	FrameSize           = 32 << 10
)

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func ValidID(value string) bool     { return idPattern.MatchString(value) }
func ValidDigest(value string) bool { return digestPattern.MatchString(value) }

type Authority struct {
	WorkerID             string `json:"worker_id" yaml:"worker_id"`
	EnrollmentGeneration uint64 `json:"enrollment_generation" yaml:"enrollment_generation"`
	ControllerID         string `json:"controller_id" yaml:"controller_id"`
	ControlEpoch         string `json:"control_epoch" yaml:"control_epoch"`
}

func (a Authority) Valid() bool {
	return ValidID(a.WorkerID) && a.EnrollmentGeneration > 0 && ValidID(a.ControllerID) && ValidID(a.ControlEpoch)
}

type Route struct {
	RuntimeInstanceID string `json:"runtime_instance_id" yaml:"runtime_instance_id"`
	LocalInstanceID   string `json:"local_instance_id" yaml:"local_instance_id"`
	BundleDigest      string `json:"bundle_digest" yaml:"bundle_digest"`
}

func (r Route) Valid() bool {
	return ValidID(r.RuntimeInstanceID) && ValidID(r.LocalInstanceID) && ValidDigest(r.BundleDigest)
}

type Envelope[T any] struct {
	Protocol  string       `json:"protocol"`
	Authority Authority    `json:"authority"`
	Node      NodeIdentity `json:"node_identity,omitzero"`
	Route     Route        `json:"route"`
	Request   T            `json:"request"`
}

type Handshake struct {
	Protocol        string      `json:"protocol"`
	Authority       Authority   `json:"authority"`
	NodeSession     string      `json:"node_session"`
	JournalID       string      `json:"journal_id"`
	HostBootID      string      `json:"host_boot_id"`
	Routes          []RouteInfo `json:"routes"`
	Coverage        string      `json:"coverage"`
	ScopedMigration bool        `json:"scoped_migration,omitempty"`
	DirectMigration bool        `json:"direct_migration,omitempty"`
}

const KnownOnly = "known_only"

type RouteInfo struct {
	Route
	BootEnvironment       bool     `json:"boot_environment,omitempty"`
	NativeStop            bool     `json:"native_stop"`
	NativeStandby         bool     `json:"native_standby"`
	ServiceDial           bool     `json:"service_dial"`
	AdmittedActions       []string `json:"admitted_actions,omitempty"`
	GuestRelay            bool     `json:"guest_relay,omitempty"`
	WaitOperation         bool     `json:"wait_operation,omitempty"`
	MigrationPrewarmRoots []string `json:"migration_prewarm_roots,omitempty"`
	MigrationRamPrecopy   bool     `json:"migration_ram_precopy,omitempty"`
}

type Empty struct{}

const MachineMetricsPath = Prefix + "/metrics/machine"

type MachineMetrics struct {
	Name      string          `json:"name"`
	Execution rt.ExecutionRef `json:"execution"`
}
type Name struct {
	Name string `json:"name"`
}

type Operation struct {
	OperationID string `json:"operation_id"`
}

type OperationChanged struct {
	Changed bool `json:"changed"`
}

type Kind struct {
	Kind string `json:"kind"`
}

type ForkControl struct {
	OperationID string         `json:"operation_id"`
	Control     rt.ForkControl `json:"control"`
}

type SystemLaunchCapabilities struct {
	Boot      rt.Capability `json:"boot"`
	Growth    rt.Capability `json:"growth"`
	KernelCow rt.Capability `json:"kernel_cow,omitzero"`
}

type Inventory struct {
	Native       rt.NativeInventory       `json:"native"`
	Capabilities map[string]rt.Capability `json:"capabilities"`
}

type ReconcileRequest struct {
	KnownIDsOnly bool     `json:"known_ids_only,omitempty"`
	JournalAfter string   `json:"journal_after,omitempty"`
	Operations   []string `json:"operations"`
	Bindings     []string `json:"bindings"`
}

const ReconcileLimit = 128

type KnownOperation struct {
	OperationID string               `json:"operation_id"`
	Receipt     *rt.OperationReceipt `json:"receipt,omitempty"`
	Issue       string               `json:"issue,omitempty"`
}

type KnownBinding struct {
	Name    string            `json:"name"`
	Binding *rt.LaunchBinding `json:"binding,omitempty"`
	Issue   string            `json:"issue,omitempty"`
}

type ReconcileResult struct {
	Coverage         string           `json:"coverage"`
	Operations       []KnownOperation `json:"operations"`
	Bindings         []KnownBinding   `json:"bindings"`
	NextJournalAfter string           `json:"next_journal_after,omitempty"`
	JournalLimited   bool             `json:"journal_limited"`
}

type GuestExec struct {
	Expected rt.ExecutionRef `json:"expected"`
	Exec     rt.ExecRequest  `json:"exec"`
}

type GuestUpload struct {
	Expected rt.ExecutionRef `json:"expected"`
	Path     string          `json:"guest_path"`
	Options  rt.FileOptions  `json:"options"`
	Contents []byte          `json:"contents"`
}

type ServiceStream struct {
	Expected   rt.ExecutionRef                 `json:"expected"`
	Port       uint16                          `json:"port"`
	Transport  string                          `json:"transport,omitempty"`
	Attachment *workerclient.NetworkAttachment `json:"attachment,omitempty"`
}

func ValidExecution(ref rt.ExecutionRef) bool {
	return ValidID(ref.InstanceID) && ValidID(ref.IncarnationID) && ref.ExecutionEpoch > 0
}

// Failure contains a safe machine-readable failure at the network boundary.
type Failure struct {
	Code       string `json:"code"`
	NativeCode string `json:"native_code,omitempty"`
}

func (f *Failure) Error() string { return "node gateway: " + f.Code }

func (f *Failure) Unwrap() error {
	code, native := "", ""
	switch f.Code {
	case CodeNotFound:
		code, native = "NOT_FOUND", "E_NOT_FOUND"
	case CodeGateClosed:
		code, native = "CONFLICT", "E_STATE_CONFLICT"
	case CodeInvalid:
		code, native = "INVALID_ARGUMENT", "E_INVALID_REQUEST"
	case CodeUnsupported:
		code, native = "NOT_SUPPORTED", "E_CAPABILITY_UNSUPPORTED"
	case CodeNativeRefused:
		if NativeRefusal(f.NativeCode) {
			code, native = "NATIVE_REFUSED", f.NativeCode
		}
	}
	if native == "" {
		return nil
	}
	return &rt.Error{Code: code, NativeCode: native, Message: f.Error()}
}

func NativeRefusal(code string) bool {
	switch code {
	case "E_CAPABILITY_UNSUPPORTED", "E_NATIVE_UNBOUND", "E_STALE_EXECUTION", "E_STATE_CONFLICT",
		"E_VOLUME_CONFLICT", "E_OPERATION_IN_PROGRESS", "E_PERMISSION_DENIED", "E_INVALID_REQUEST",
		"E_VOLUME_GENERATION_MISMATCH", "E_STATEPOINT_CORRUPT", "E_BUNDLE_UNAVAILABLE", "E_FENCE_UNPROVEN",
		"E_RESOURCE_UNAVAILABLE", "E_RESOURCE_LIMIT", "E_RESOURCE_PRESSURE", "E_VOLUME_REQUIRES_STOPPED",
		"E_VOLUME_STORAGE_NOT_APPLIED", "E_VOLUME_BUSY", "E_STALE_REVISION", "E_NOT_FOUND", "E_IDEMPOTENCY_CONFLICT":
		return true
	default:
		return false
	}
}

func (f *Failure) Is(target error) bool {
	switch f.Code {
	case CodeInvalid, CodeMigrationRootUnavailable, CodeMigrationPrecopyUnavailable:
		return target == rt.ErrInvalid
	case CodeConflict:
		return target == rt.ErrConflict
	case CodeNotFound:
		return target == rt.ErrNotFound
	case CodeUnsupported, CodeRoute:
		return target == rt.ErrUnsupported
	case CodeUnknown:
		return target == rt.ErrUncertain || target == rt.ErrUnavailable
	case CodeUnavailable, CodeBusy, CodeAuthority:
		return target == rt.ErrUnavailable
	case CodeGateClosed:
		return target == rt.ErrConflict
	case CodeNativeRefused:
		switch f.NativeCode {
		case "E_VOLUME_REQUIRES_STOPPED":
			return target == rt.ErrVolumeRequiresStopped || target == rt.ErrConflict
		case "E_STALE_REVISION", "E_STALE_EXECUTION", "E_STATE_CONFLICT", "E_VOLUME_CONFLICT", "E_VOLUME_BUSY", "E_IDEMPOTENCY_CONFLICT":
			return target == rt.ErrConflict
		case "E_NOT_FOUND":
			return target == rt.ErrNotFound
		}
		return false
	default:
		return false
	}
}

func FailureCode(err error) string {
	var failure *Failure
	switch {
	case errors.As(err, &failure):
		return failure.Code
	case errors.Is(err, rt.ErrUncertain):
		return CodeUnknown
	case errors.Is(err, rt.ErrInvalid):
		return CodeInvalid
	case errors.Is(err, rt.ErrNotFound):
		return CodeNotFound
	case errors.Is(err, rt.ErrConflict):
		return CodeConflict
	case errors.Is(err, rt.ErrUnsupported):
		return CodeUnsupported
	default:
		return CodeUnavailable
	}
}

const (
	GuestAgentStreamPath = Prefix + "/streams/guest-agent"
	GatePath             = Prefix + "/maintenance/gate"
	SetGatePath          = Prefix + "/maintenance/set-gate"
	GateActive           = "active"
	GateCordoned         = "cordoned"
	GateDraining         = "draining"
	CodeGateClosed       = "REMOTE_GATE_CLOSED"
)

type Gate struct {
	Mode     string `json:"mode"`
	Revision uint64 `json:"revision"`
	Coverage string `json:"coverage"`
}

type SetGate struct {
	Mode             string `json:"mode"`
	ExpectedRevision uint64 `json:"expected_revision"`
	RestrictOnly     bool   `json:"restrict_only,omitempty"`
}

const (
	WorkerPath                = "/node/v1/worker/"
	OverlayStatusPath         = WorkerPath + "overlay/status"
	OverlayRoutesPath         = WorkerPath + "overlay/routes"
	OverlayFencePath          = WorkerPath + "overlay/fence-transfer"
	GuestRelayStreamPath      = Prefix + "/streams/guest-relay"
	SubmitBootEnvironmentPath = Prefix + "/operations/boot-environment"
	SamplePath                = Prefix + "/sample"
	SavedFilesPath            = Prefix + "/backup/saved-files"
	BackupManifestPath        = Prefix + "/backup/manifest"
	BackupMemberPath          = Prefix + "/backup/member"
	BackupReleasePath         = Prefix + "/backup/release"
	BackupSizeHeader          = "X-Node-Backup-Bytes"
	BackupManifestHeader      = "X-Node-Manifest-Digest"
	BackupDigestTrailer       = "X-Node-Content-Digest"
	BackupSelectionLimit      = 2 << 20
	VolumeConsumerPath        = Prefix + "/volume/consumer"
	VolumeObservePath         = Prefix + "/volume/observe"
	VolumeApplyPath           = Prefix + "/volume/apply"
	StorageSlots              = 2
)

var journalIDPattern = regexp.MustCompile(`^journal-[0-9a-f]{64}$`)

func ValidJournalID(id string) bool { return journalIDPattern.MatchString(id) }

type NodeIdentity struct {
	JournalID   string `json:"journal_id"`
	NodeSession string `json:"node_session"`
}

func (id NodeIdentity) Valid() bool { return ValidJournalID(id.JournalID) && ValidID(id.NodeSession) }
func (h Handshake) Identity() NodeIdentity {
	return NodeIdentity{JournalID: h.JournalID, NodeSession: h.NodeSession}
}

func ManagedInstanceID(localInstanceID, name string) string {
	digest := sha256.Sum256([]byte(name))
	return "i-" + localInstanceID + "-" + hex.EncodeToString(digest[:])
}

func OwnsManagedInstance(localInstanceID, instanceID string) bool {
	tail, ok := strings.CutPrefix(instanceID, "i-"+localInstanceID+"-")
	if !ok || !ValidID(localInstanceID) || !ValidID(instanceID) || len(tail) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(tail)
	return err == nil
}

func BackupSuffix(instance, bundle string) string {
	d := sha256.Sum256([]byte(instance + "\x00" + bundle))
	return hex.EncodeToString(d[:12])
}

func ValidMember(member string) bool {
	return len(member) < 1024 && path.Clean(member) == member && !strings.ContainsAny(member, "\\\x00") &&
		(strings.HasPrefix(member, "blocks/") || strings.HasPrefix(member, "statepoints/"))
}

func SavedFileFault(code string) bool {
	switch code {
	case "SAVED_FILE_UNAVAILABLE", "FILE_NOT_FOUND", "FILE_TYPE", "FILE_TOO_LARGE", "FILE_RANGE", "RESOURCE_LIMIT":
		return true
	default:
		return false
	}
}

type BackupSelection struct {
	ID                   string                       `json:"backup_id"`
	Reader               string                       `json:"state_reader_id"`
	Captures             []workerclient.BackupCapture `json:"captures"`
	Generations          []string                     `json:"generation_ids"`
	RequireMemberDigests bool                         `json:"require_member_digests,omitempty"`
	SourceBundle         string                       `json:"source_bundle_digest,omitempty"`
	SourceManifest       json.RawMessage              `json:"source_bundle_manifest,omitempty"`
}
type BackupMember struct {
	ID           string `json:"backup_id"`
	Member       string `json:"member,omitempty"`
	SourceBundle string `json:"source_bundle_digest,omitempty"`
}

type BootEnvironment struct {
	Launch      *rt.LaunchSubmission      `json:"launch,omitempty"`
	Migration   *MigrationBootEnvironment `json:"migration,omitempty"`
	Environment rt.BootEnvironmentAttempt `json:"environment"`
	Nonce       string                    `json:"nonce"`
	Values      map[string][]byte         `json:"values"`
}
type MigrationBootEnvironment struct {
	Ticket rt.MigrationTicket `json:"ticket"`
	Probe  bool               `json:"probe,omitempty"`
}

type Artifact struct {
	Digest     string `json:"content_digest"`
	Generation string `json:"local_generation_id"`
	Bytes      int64  `json:"capacity_bytes,omitempty"`
}
type RequestedRoute struct {
	Route
	Artifacts []Artifact `json:"artifacts,omitempty"`
}
type AdmissionQuery struct {
	RuntimeInstanceID string `json:"runtime_instance_id"`
	OperationID       string `json:"operation_id"`
	Digest            string `json:"native_digest"`
	Attempt           int64  `json:"attempt"`
	NativeAttempt     int64  `json:"native_attempt"`
}
type AccessWakeQuery struct {
	RuntimeInstanceID string `json:"runtime_instance_id"`
	OperationID       string `json:"operation_id"`
}
type AccessWakeAdmission struct {
	AccessWakeQuery
	Receipt rt.OperationReceipt `json:"receipt"`
}
type SampleRequest struct {
	Nonce       string            `json:"nonce"`
	Routes      []RequestedRoute  `json:"routes"`
	AccessWakes []AccessWakeQuery `json:"access_wakes,omitempty"`
	Pending     []AdmissionQuery  `json:"pending,omitempty"`
}
type SampleReply struct {
	AccessWakes []AccessWakeAdmission `json:"access_wakes,omitempty"`
	Sample      placement.Sample      `json:"sample"`
	Artifacts   map[string][]Artifact `json:"artifacts"`
	Admissions  []placement.Admission `json:"admissions,omitempty"`
}

type VolumeLookup struct {
	VolumeID string `json:"volume_id"`
	OwnerID  string `json:"owner_id"`
}
type VolumeMutation struct {
	OperationID      string        `json:"operation_id"`
	RequestDigest    string        `json:"request_digest"`
	VolumeID         string        `json:"volume_id"`
	OwnerID          string        `json:"owner_id"`
	ExpectedRevision int64         `json:"expected_revision"`
	Command          VolumeCommand `json:"command"`
}
type VolumeCommand struct {
	Action           string `json:"action"`
	CapacityBytes    int64  `json:"capacity_bytes,omitempty"`
	Lifecycle        string `json:"lifecycle,omitempty"`
	SourceSnapshotID string `json:"source_snapshot_id,omitempty"`
	SnapshotID       string `json:"snapshot_id,omitempty"`
	AttachmentID     string `json:"attachment_id,omitempty"`
	InstanceID       string `json:"instance_id,omitempty"`
	ExecutionEpoch   *int64 `json:"execution_epoch,omitempty"`
	DeviceKey        string `json:"device_key,omitempty"`
	Mode             string `json:"mode,omitempty"`
	ForkPolicy       string `json:"fork_policy,omitempty"`
	CapturePolicy    string `json:"capture_policy,omitempty"`
}

func VolumeMatches(scope Route, target VolumeLookup, v rt.VolumeObservation) bool {
	return v.Schema == "Volume/1" && v.ID == target.VolumeID && v.OwnerID == target.OwnerID &&
		v.RouteID == "deep" && v.BundleDigest == scope.BundleDigest && v.Revision > 0 &&
		(v.State == "available" || v.State == "changing" || v.State == "deleted") &&
		(v.State != "available" || (v.CapacityBytes > 0 && ValidID(v.HeadResourceID)))
}

var LifecycleActions = []string{
	"QueryLifecycleEvents", "QueryHostActivity", "GetLifecycleStatus", "ApplyLifecyclePolicy",
	"ReportActivity", "AcquireActivityHold", "ReleaseActivityHold", "AcquireRunningLease",
	"RenewRunningLease", "ReleaseRunningLease", "RequestWake", "AuthorizeWakeActivation",
	"CancelWakeDemand", "CloseAccessProtection", "QueryProtection", "RetireStoppedInstance",
}

type PolicyRequest struct {
	Expected    workerclient.Execution `json:"expected"`
	OperationID string                 `json:"operation_id,omitempty"`
	Payload     json.RawMessage        `json:"payload"`
}
type WorkerResult[T any] struct {
	Value T                   `json:"value"`
	Fault *workerclient.Fault `json:"fault,omitempty"`
}
type ResourceChange struct {
	Expected    workerclient.Execution      `json:"expected"`
	OperationID string                      `json:"operation_id"`
	Change      workerclient.ResourceChange `json:"change"`
}
type CPULimit struct {
	Expected    workerclient.Execution `json:"expected"`
	OperationID string                 `json:"operation_id"`
	Millicpus   *uint32                `json:"millicpus"`
}
type PacketRule struct {
	Expected    workerclient.Execution      `json:"expected"`
	Rule        workerclient.PacketWakeRule `json:"rule"`
	OperationID string                      `json:"operation_id,omitempty"`
	Digest      string                      `json:"request_digest,omitempty"`
}
type CaptureRef struct {
	Expected    workerclient.Execution `json:"expected"`
	OperationID string                 `json:"operation_id"`
	Digest      string                 `json:"request_digest"`
	CaptureID   string                 `json:"capture_id"`
}
type ReleaseCapture struct {
	OperationID  string `json:"source_operation_id"`
	CaptureID    string `json:"capture_id"`
	Digest       string `json:"manifest_digest"`
	SourceBundle string `json:"source_bundle_digest,omitempty"`
}
