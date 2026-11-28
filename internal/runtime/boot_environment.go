package runtime

import "context"

const BootEnvironmentCapability = "boot.environment"

// EnvironmentRevision identifies the resolver inputs, independently of any
// individual credential value.
type EnvironmentRevision struct {
	Catalog int64 `json:"catalog"`
	Machine int64 `json:"machine"`
}

type BootEnvironmentAttempt struct {
	Revision   EnvironmentRevision `json:"revision"`
	Commitment string              `json:"commitment"`
	ExpiresMS  int64               `json:"expires_ms"`
}

// BootEnvironmentProof is returned only after the Worker has accepted the
// application acknowledgement from the exact registered execution.
type BootEnvironmentProof struct {
	Revision  EnvironmentRevision `json:"revision"`
	Execution ExecutionRef        `json:"execution"`
}

type BootEnvironmentLauncher interface {
	SubmitLaunchEnvironment(context.Context, LaunchSubmission, BootEnvironmentAttempt, string, map[string]string) (OperationReceipt, error)
}

// MigrationBootDelivery identifies a prepared cold target's unbound launch slot.
type MigrationBootDelivery struct {
	OperationID   string        `json:"operation_id"`
	RequestDigest string        `json:"request_digest"`
	Expected      LaunchBinding `json:"expected"`
}

func (t MigrationTicket) BootDelivery() MigrationBootDelivery {
	return MigrationBootDelivery{
		OperationID: t.TargetOperationID(), RequestDigest: t.Digest(),
		Expected: LaunchBinding{InstanceID: t.Target.Execution.InstanceID, ExecutionEpoch: t.Target.Execution.ExecutionEpoch - 1},
	}
}

func (d MigrationBootDelivery) Matches(t MigrationTicket, receipt OperationReceipt, attempt BootEnvironmentAttempt) bool {
	if receipt.OperationID != d.OperationID || receipt.RequestDigest != d.RequestDigest ||
		receipt.RouteID != "deep" || receipt.InstanceID != d.Expected.InstanceID ||
		receipt.BundleDigest != t.Target.BundleDigest || receipt.ExpectedExecutionEpoch != d.Expected.ExecutionEpoch ||
		receipt.ExpectedIncarnationID != nil || receipt.Kind != Launch || receipt.Revision < 1 {
		return false
	}
	switch receipt.Phase {
	case "NEW":
		return true
	case "COMPLETED":
		proof := receipt.BootEnvironment
		return receipt.Execution != nil && *receipt.Execution == t.Target.Execution &&
			proof != nil && proof.Revision == attempt.Revision && proof.Execution == t.Target.Execution
	default:
		return false
	}
}

type MigrationBootEnvironmentLauncher interface {
	CheckMigrationBootEnvironment(context.Context, MigrationTicket) error
	SubmitMigrationBootEnvironment(context.Context, MigrationTicket, BootEnvironmentAttempt, string, map[string]string) (OperationReceipt, error)
}

func BootEnvironmentUnavailable() error {
	return &CapabilityError{Capability: BootEnvironmentCapability, Status: Capability{
		Status: "unsupported", ReasonCode: "BOOT_ENVIRONMENT_TRANSPORT_REQUIRED", Message: "The selected Runtime and Worker do not support System boot environment delivery",
	}}
}
