package nodeproto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	rt "sandbox-platform/internal/runtime"
)

const (
	MigrationStepPath         = Prefix + "/worker/migration/step"
	MigrationReceivePath      = Prefix + "/worker/migration/receive"
	MigrationManifestPath     = Prefix + "/worker/migration/manifest"
	MigrationTemplateRootPath = Prefix + "/worker/migration/template-root"
)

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
	switch m.Request.Step {
	case rt.MigrationInspectSource, rt.MigrationPreflightTarget, rt.MigrationPrewarmTarget, rt.MigrationHoldSource, rt.MigrationPrepareTarget,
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

type MigrationExport struct {
	Hold MigrationStep `json:"hold"`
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
const CodeMigrationRootUnavailable = "MIGRATION_TEMPLATE_ROOT_UNAVAILABLE"

func MigrationRootMember(generation string) string {
	return "blocks/" + generation + "/data"
}

type MigrationReuseOffer struct {
	Node  NodeIdentity `json:"node"`
	Roots []string     `json:"roots"`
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
}
