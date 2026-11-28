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

func BootEnvironmentUnavailable() error {
	return &CapabilityError{Capability: BootEnvironmentCapability, Status: Capability{
		Status: "unsupported", ReasonCode: "BOOT_ENVIRONMENT_TRANSPORT_REQUIRED", Message: "The selected Runtime and Worker do not support System boot environment delivery",
	}}
}
