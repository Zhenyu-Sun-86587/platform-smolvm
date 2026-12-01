package nodeproto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	rt "sandbox-platform/internal/runtime"
)

const (
	MigrationStepPath           = Prefix + "/worker/migration/step"
	MigrationPermitPath         = Prefix + "/worker/migration/permit"
	MigrationSendPath           = Prefix + "/worker/migration/send"
	MigrationReceivePath        = Prefix + "/worker/migration/receive"
	MigrationPrecopyReceivePath = Prefix + "/worker/migration/precopy-receive"
	MigrationPrecopyAbortPath   = Prefix + "/worker/migration/precopy-abort"
)

const MigrationPeerALPN = "smolvm-migration/1"

type MigrationPermitRequest struct {
	Step      MigrationStep `json:"step"`
	Source    Authority     `json:"source"`
	SourcePin string        `json:"source_pin"`
	Round     uint32        `json:"round,omitempty"`
}

type MigrationPermit struct {
	Authorization string `json:"authorization"`
	Certificate   []byte `json:"certificate"`
	Session       string `json:"session"`
	Socket        string `json:"socket,omitempty"`
}

type MigrationSend struct {
	Step       MigrationStep        `json:"step"`
	Target     Authority            `json:"target"`
	TargetPin  string               `json:"target_pin"`
	Origin     string               `json:"origin"`
	ServerName string               `json:"server_name,omitempty"`
	Socket     string               `json:"socket,omitempty"`
	Permit     MigrationPermit      `json:"permit"`
	Round      uint32               `json:"round,omitempty"`
	MaxBytes   uint64               `json:"max_bytes,omitempty"`
	Reuse      *MigrationReuseOffer `json:"reuse,omitempty"`
}

type MigrationStep struct {
	Request      rt.MigrationStepRequest `json:"request"`
	TicketDigest string                  `json:"ticket_digest"`
}

func (m MigrationStep) Valid() bool {
	ticket := m.Request.Ticket
	if !ValidID(ticket.ID) || !ValidID(ticket.MachineID) || m.TicketDigest != ticket.Digest() ||
		(ticket.Mode != rt.MigrationCold && ticket.Mode != rt.MigrationLive) ||
		ticket.Source.WorkerID == ticket.Target.WorkerID ||
		ticket.Source.BundleDigest != ticket.Target.BundleDigest || ticket.Source.ReaderID != ticket.Target.ReaderID ||
		ticket.Source.OwnerEpoch < 1 || ticket.Target.OwnerEpoch < 1 || ticket.Target.OwnerEpoch-1 != ticket.Source.OwnerEpoch {
		return false
	}
	for _, ep := range []rt.MigrationEndpoint{ticket.Source, ticket.Target} {
		if !ValidID(ep.WorkerID) || !ValidID(ep.RuntimeInstanceID) || !ValidID(ep.LocalInstanceID) ||
			!ValidID(ep.RuntimeName) || !ValidID(ep.BindingID) || ep.Generation < 1 || !ValidDigest(ep.BundleDigest) ||
			ep.ReaderID == "" || len(ep.ReaderID) > 512 ||
			(ep.Execution.IncarnationID != "" && !ValidExecution(ep.Execution)) ||
			ep.Execution.ExecutionEpoch < 1 || ManagedInstanceID(ep.LocalInstanceID, ep.RuntimeName) != ep.Execution.InstanceID {
			return false
		}
	}
	if a := m.Request.BootEnvironment; a != nil {
		if ticket.Mode != rt.MigrationCold || !ValidDigest(a.Commitment) || a.ExpiresMS < 1 ||
			a.Revision.Catalog < 1 || a.Revision.Machine < 1 {
			return false
		}
		switch m.Request.Step {
		case rt.MigrationPreflightTarget, rt.MigrationPrepareTarget, rt.MigrationActivateTarget:
		default:
			return false
		}
	}
	if m.Request.Step == rt.MigrationPrewarmTarget {
		if _, ok := InspectedTemplateRoot(ticket, m.Request.Hold); !ok || m.Request.Decision != nil {
			return false
		}
	}
	if m.Request.Step == rt.MigrationPrecopyTarget {
		if ticket.Mode != rt.MigrationLive || m.Request.Decision != nil {
			return false
		}
	}
	switch m.Request.Step {
	case rt.MigrationInspectSource, rt.MigrationPreflightTarget, rt.MigrationPrewarmTarget, rt.MigrationPrecopyTarget, rt.MigrationHoldSource, rt.MigrationPrepareTarget,
		rt.MigrationFenceSource, rt.MigrationActivateTarget, rt.MigrationAbortTarget, rt.MigrationResumeSource,
		rt.MigrationFinalizeSource, rt.MigrationFinalizeTarget:
		return ValidExecution(ticket.Target.Execution) &&
			(ticket.Mode == rt.MigrationCold || ValidExecution(ticket.Source.Execution))
	default:
		return false
	}
}

func MigrationBackupID(ticket rt.MigrationTicket) string {
	digest := sha256.Sum256([]byte(ticket.Digest()))
	return "migration-" + hex.EncodeToString(digest[:16]) + "-" +
		BackupSuffix(ticket.Source.RuntimeInstanceID, ticket.Source.BundleDigest)
}

func MigrationWarmImportID(ticket rt.MigrationTicket) string {
	digest := sha256.Sum256([]byte(ticket.ID))
	return "migration-warm-" + hex.EncodeToString(digest[:16])
}

type MigrationSourceDetails struct {
	GenerationIDs []string `json:"generation_ids"`
	CaptureOp     string   `json:"capture_operation_id,omitempty"`
}

type MigrationTemplateRoot struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
	Bytes  int64  `json:"bytes"`
	Sealed bool   `json:"sealed,omitempty"`
}

func InspectedTemplateRoot(ticket rt.MigrationTicket, inspection *rt.MigrationReceipt) (MigrationTemplateRoot, bool) {
	step := rt.MigrationStepRequest{Ticket: ticket, Step: rt.MigrationInspectSource}
	if ticket.Mode != rt.MigrationLive || inspection == nil || !step.Matches(*inspection) {
		return MigrationTemplateRoot{}, false
	}
	var details struct {
		Root MigrationTemplateRoot `json:"prewarm_template_root"`
	}
	if err := json.Unmarshal(inspection.Details, &details); err != nil {
		return MigrationTemplateRoot{}, false
	}
	root := details.Root
	return root, ValidID(root.ID) && ValidDigest(root.Digest) && root.Bytes > 0 && root.Bytes%512 == 0
}

const MigrationHeaderLimit = 32 << 20
const MigrationRootLimit = 128
const MigrationPrecopyChunkLimit = 65536
const CodeMigrationRootUnavailable = "MIGRATION_TEMPLATE_ROOT_UNAVAILABLE"
const CodeMigrationPrecopyUnavailable = "MIGRATION_PRECOPY_UNAVAILABLE"

func MigrationRootMember(generation string) string {
	return "blocks/" + generation + "/data"
}

func ValidPrecopyChunkHash(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func MigrationStatePointChunkHash(member string) (string, bool) {
	if !strings.HasPrefix(member, "statepoints/") {
		return "", false
	}
	rest := strings.TrimPrefix(member, "statepoints/")
	id, hash, ok := strings.Cut(rest, "/objects/")
	if !ok || !ValidID(id) || !ValidPrecopyChunkHash(hash) {
		return "", false
	}
	return hash, true
}

type MigrationPrecopyCap struct {
	Supported     bool   `json:"supported"`
	ManualProtect bool   `json:"manual_protect,omitempty"`
	PageSize      uint64 `json:"page_size,omitempty"`
	ChunkSize     uint64 `json:"chunk_size,omitempty"`
	TotalRamBytes uint64 `json:"total_ram_bytes,omitempty"`
	Blocker       string `json:"blocker,omitempty"`
}

func InspectedPrecopyCap(ticket rt.MigrationTicket, inspection *rt.MigrationReceipt) (MigrationPrecopyCap, bool) {
	step := rt.MigrationStepRequest{Ticket: ticket, Step: rt.MigrationInspectSource}
	if ticket.Mode != rt.MigrationLive || inspection == nil || !step.Matches(*inspection) {
		return MigrationPrecopyCap{}, false
	}
	var details struct {
		Precopy *MigrationPrecopyCap `json:"precopy_ram_v1"`
	}
	if err := json.Unmarshal(inspection.Details, &details); err != nil || details.Precopy == nil {
		return MigrationPrecopyCap{}, false
	}
	cap := *details.Precopy
	return cap, cap.Supported && cap.TotalRamBytes > 0 && cap.ChunkSize > 0
}

type MigrationPrecopyRoundRequest struct {
	Step     MigrationStep `json:"step"`
	Round    uint32        `json:"round"`
	MaxBytes uint64        `json:"max_bytes,omitempty"`
}

type MigrationPrecopyRoundSummary struct {
	Round                  uint32  `json:"round"`
	ManualProtect          bool    `json:"manual_protect"`
	Tainted                bool    `json:"tainted"`
	TaintReason            *string `json:"taint_reason,omitempty"`
	TotalRamBytes          uint64  `json:"total_ram_bytes"`
	TotalChunks            int     `json:"total_chunks"`
	KvmDirtyPages          uint64  `json:"kvm_dirty_pages"`
	UserspaceDirtyPages    uint64  `json:"userspace_dirty_pages"`
	CombinedDirtyPages     uint64  `json:"combined_dirty_pages"`
	RepeatedDirtyPages     uint64  `json:"repeated_dirty_pages"`
	DirtyChunksThisRound   int     `json:"dirty_chunks_this_round"`
	RemainingPendingChunks int     `json:"remaining_pending_chunks"`
	ZeroChunksCount        int     `json:"zero_chunks_count"`
	WireChunks             int     `json:"wire_chunks"`
	WireBytes              uint64  `json:"wire_bytes"`
	ChunksStored           int     `json:"chunks_stored"`
	BytesStored            uint64  `json:"bytes_stored"`
	HarvestUS              uint64  `json:"harvest_us"`
	ReadUS                 uint64  `json:"read_us"`
	ArmIoctlUS             uint64  `json:"arm_ioctl_us,omitempty"`
	ExtentScanUS           uint64  `json:"extent_scan_us,omitempty"`
	RAMCopyUS              uint64  `json:"ram_copy_us,omitempty"`
	ArmingSlots            uint64  `json:"arming_slots,omitempty"`
	CompressUS             uint64  `json:"compress_us"`
	VerifyUS               uint64  `json:"verify_us"`
}

type MigrationReuseOffer struct {
	Session       string            `json:"session"`
	Roots         []string          `json:"roots,omitempty"`
	PrecopyChunks map[string]string `json:"precopy_chunks,omitempty"`
}

type MigrationStepResult struct {
	WorkerResult[rt.MigrationReceipt]
	Reuse *MigrationReuseOffer `json:"reuse_template_roots,omitempty"`
}

type MigrationReceive[Manifest any] struct {
	Step                 MigrationStep `json:"step"`
	Manifest             Manifest      `json:"manifest"`
	WorkerManifestDigest string        `json:"worker_manifest_digest"`
	ReusedRoots          []string      `json:"reused_template_roots,omitempty"`
	ReusedPrecopyChunks  []string      `json:"reused_precopy_chunks,omitempty"`
}
