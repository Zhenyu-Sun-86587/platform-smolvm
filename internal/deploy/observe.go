package deploy

import (
	"context"
	"encoding/json"
)

const (
	Present  = "present"
	Missing  = "missing"
	Unknown  = "unknown"
	Mismatch = "mismatch"
)

// Observer supplies read-only evidence for the configured target.
type Observer interface {
	Observe(context.Context, Config, Target) (Observation, error)
}

type ObserverFunc func(context.Context, Config, Target) (Observation, error)

func (f ObserverFunc) Observe(ctx context.Context, config Config, target Target) (Observation, error) {
	return f(ctx, config, target)
}

type Observation struct {
	Recorded               json.RawMessage         `json:"recorded,omitempty"`
	Install                InstallObservation      `json:"install"`
	Lock                   LockObservation         `json:"lock"`
	Paths                  []PathObservation       `json:"paths,omitempty"`
	Units                  []UnitObservation       `json:"units,omitempty"`
	PlatformSchema         *SchemaObservation      `json:"platform_schema,omitempty"`
	WorkerSchema           *SchemaObservation      `json:"worker_schema,omitempty"`
	Bundle                 BundleObservation       `json:"runtime_bundle"`
	ReaderHistory          string                  `json:"reader_history,omitempty"`
	ReaderHistoryDetail    string                  `json:"reader_history_detail,omitempty"`
	ReaderReferencesState  string                  `json:"reader_references_state,omitempty"`
	ReaderReferencesDetail string                  `json:"reader_references_detail,omitempty"`
	Readers                []ReaderObservation     `json:"readers,omitempty"`
	ReaderReferences       []ReaderReference       `json:"reader_references,omitempty"`
	Capabilities           []CapabilityObservation `json:"capabilities,omitempty"`
	WorkerActivity         string                  `json:"worker_activity,omitempty"`
	WorkerBroker           string                  `json:"worker_broker,omitempty"`
	Findings               []Finding               `json:"findings,omitempty"`
}

type InstallObservation struct {
	State         string `json:"state"`
	Detail        string `json:"detail,omitempty"`
	Revision      string `json:"revision,omitempty"`
	Release       string `json:"release,omitempty"`
	ReleaseDigest string `json:"release_digest,omitempty"`
	ConfigDigest  string `json:"config_digest,omitempty"`
	BundleDigest  string `json:"bundle_digest,omitempty"`
	ReaderID      string `json:"state_reader_id,omitempty"`
}

type LockObservation struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	Path   string `json:"path,omitempty"`
	Held   bool   `json:"held"`
}

type PathObservation struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	Path   string `json:"path"`
	Kind   string `json:"kind,omitempty"`
	Digest string `json:"digest,omitempty"`
}

type UnitObservation struct {
	State    string `json:"state"`
	Detail   string `json:"detail,omitempty"`
	Name     string `json:"name"`
	Activity string `json:"activity,omitempty"`
	Digest   string `json:"digest,omitempty"`
}

type SchemaObservation struct {
	State   string `json:"state"`
	Detail  string `json:"detail,omitempty"`
	Version int    `json:"version,omitempty"`
}

type BundleObservation struct {
	State    string `json:"state"`
	Detail   string `json:"detail,omitempty"`
	Path     string `json:"path,omitempty"`
	Digest   string `json:"digest,omitempty"`
	ReaderID string `json:"state_reader_id,omitempty"`
}

type ReaderObservation struct {
	BundleObservation
	Security string `json:"security,omitempty"`
}

type ReaderReference struct {
	Kind         string `json:"kind"`
	ID           string `json:"id"`
	BundleDigest string `json:"bundle_digest"`
	ReaderID     string `json:"state_reader_id,omitempty"`
	TargetID     string `json:"target_id,omitempty"`
}

type CapabilityObservation struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	Domain string `json:"route_domain_id,omitempty"`
	Value  string `json:"value,omitempty"`
}

type Finding struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	TargetID string `json:"target_id,omitempty"`
	Subject  string `json:"subject,omitempty"`
	Message  string `json:"message"`
}

const (
	SeverityBlocker = "blocker"
	SeverityUnknown = "unknown"
	SeverityWarning = "warning"
)
