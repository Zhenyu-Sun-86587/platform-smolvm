package placement

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	rt "sandbox-platform/internal/runtime"
)

const (
	Auto   = "auto"
	Pinned = "pinned"

	SourceWorkerBudget = "resourced.QueryWorkerBudget"
	MaxQueryDuration   = 5 * time.Second
	DefaultSampleAge   = 15 * time.Second
)

type Resources struct {
	VCPUs        int64 `json:"vcpus"`
	MemoryMiB    int64 `json:"memory_mib"`
	StorageBytes int64 `json:"storage_bytes"`
	HeavySlots   int64 `json:"heavy_slots"`
}

func (r Resources) Valid() bool {
	return r.VCPUs >= 0 && r.MemoryMiB >= 0 && r.StorageBytes >= 0 && r.HeavySlots >= 0
}

// Subtract floors the result at zero. A shrinking Worker budget must block
// further placement even when outstanding reservations exceed local capacity.
func (r Resources) Subtract(s Resources) Resources {
	return Resources{
		VCPUs:        max(0, r.VCPUs-s.VCPUs),
		MemoryMiB:    max(0, r.MemoryMiB-s.MemoryMiB),
		StorageBytes: max(0, r.StorageBytes-s.StorageBytes),
		HeavySlots:   max(0, r.HeavySlots-s.HeavySlots),
	}
}

func (r Resources) Fits(available Resources) bool {
	return r.VCPUs <= available.VCPUs && r.MemoryMiB <= available.MemoryMiB &&
		r.StorageBytes <= available.StorageBytes && r.HeavySlots <= available.HeavySlots
}

type Budget struct {
	Capacity              Resources       `json:"capacity"`
	Allocated             Resources       `json:"allocated"`
	Physical              *Resources      `json:"physical,omitempty"`
	StorageAvailableBytes *int64          `json:"storage_available_bytes,omitempty"`
	StorageMinFreeBytes   *int64          `json:"storage_min_free_bytes,omitempty"`
	Pressure              *WorkerPressure `json:"pressure,omitempty"`
	MemoryOversubscribed  *bool           `json:"memory_oversubscribed,omitempty"`
}

const (
	PressureNormal   = "normal"
	PressureSoft     = "soft"
	PressureHigh     = "high"
	PressureCritical = "critical"
)

// WorkerPressure is sampled by the broker, including the VM slice limits.
// PSI is expressed as a percentage and is absent when unavailable.
type WorkerPressure struct {
	Level              string   `json:"level"`
	HeadroomBytes      *int64   `json:"headroom_bytes"`
	MemoryPSISomeAvg10 *float64 `json:"memory_psi_some_avg10,omitempty"`
	MemoryPSIFullAvg10 *float64 `json:"memory_psi_full_avg10,omitempty"`
	CPUPSISomeAvg10    *float64 `json:"cpu_psi_some_avg10,omitempty"`
}

func (b Budget) Validate() error {
	if !b.Capacity.Valid() || !b.Allocated.Valid() || b.Capacity.VCPUs == 0 || b.Capacity.MemoryMiB == 0 {
		return errors.New("invalid Worker budget")
	}
	if b.Physical == nil && b.StorageAvailableBytes == nil && b.StorageMinFreeBytes == nil && b.Pressure == nil &&
		b.MemoryOversubscribed == nil {
		return nil // Historical Worker.
	}
	if b.Physical == nil || b.StorageAvailableBytes == nil || b.StorageMinFreeBytes == nil || b.Pressure == nil ||
		!b.Physical.Valid() || b.Physical.VCPUs == 0 || b.Physical.MemoryMiB == 0 || b.Physical.StorageBytes == 0 ||
		*b.StorageAvailableBytes < 0 || *b.StorageAvailableBytes > b.Physical.StorageBytes || *b.StorageMinFreeBytes < 0 ||
		b.Pressure.HeadroomBytes == nil || *b.Pressure.HeadroomBytes < 0 {
		return errors.New("invalid or incomplete Worker physical budget")
	}
	switch b.Pressure.Level {
	case PressureNormal, PressureSoft, PressureHigh, PressureCritical:
	default:
		return errors.New("invalid Worker pressure level")
	}
	for _, psi := range []*float64{b.Pressure.MemoryPSISomeAvg10, b.Pressure.MemoryPSIFullAvg10, b.Pressure.CPUPSISomeAvg10} {
		if psi != nil && (math.IsNaN(*psi) || *psi < 0 || *psi > 100) {
			return errors.New("invalid Worker PSI average")
		}
	}
	return nil
}

// Pressure is the legacy Node pressure view retained for older controllers.
type Pressure struct {
	AvailableMemoryMiB int64 `json:"available_memory_mib"`
	DiskFreeBytes      int64 `json:"disk_free_bytes"`
	MemoryStalled      bool  `json:"memory_stalled"`
	DiskStalled        bool  `json:"disk_stalled"`
}

type Session struct {
	HostBootID      string `json:"host_boot_id"`
	BrokerSessionID string `json:"broker_session_id"`
	NodeSessionID   string `json:"node_session_id"`
}

func (s Session) Valid() bool {
	return s.HostBootID != "" && s.BrokerSessionID != "" && s.NodeSessionID != ""
}

type Network struct {
	ID            string `json:"network_id"`
	CIDR          string `json:"cidr"`
	RouteDomainID string `json:"route_domain_id,omitempty"`
}
type RuntimeProfile struct {
	RuntimeVersion    string    `json:"runtime_version,omitempty"`
	Networks          []Network `json:"networks,omitempty"`
	DefaultNetwork    string    `json:"default_network,omitempty"`
	RuntimeInstanceID string    `json:"runtime_instance_id"`
	LocalInstanceID   string    `json:"local_instance_id"`
	BundleID          string    `json:"bundle_id"`
	Reader            string    `json:"reader,omitempty"`
	Architecture      string    `json:"architecture"`
	Hypervisor        string    `json:"hypervisor"`
	RuntimeProcessID  string    `json:"runtime_process_id"`
	Ready             bool      `json:"ready"`
	Capabilities      []string  `json:"capabilities,omitempty"`
	Artifacts         []string  `json:"artifacts,omitempty"`
	CachedArtifacts   []string  `json:"cached_artifacts,omitempty"`
}

// LaunchNetwork resolves a public selection against this runtime's reported topology.
// Older nodes can still place cold launches when their sample omits the route domain.
func (p RuntimeProfile) LaunchNetwork(selection *rt.LaunchNetwork) (*rt.LaunchNetwork, bool) {
	if (selection == nil || selection.NetworkID == "") && p.DefaultNetwork == "" {
		return nil, true
	}
	id, mode := p.DefaultNetwork, rt.NativeNetwork
	if selection != nil {
		if selection.NetworkID != "" {
			id = selection.NetworkID
		}
		if selection.Mode != "" {
			mode = selection.Mode
		}
	}
	for _, n := range p.Networks {
		if n.ID == id && n.RouteDomainID != "" && n.CIDR != "" {
			if selection != nil && (selection.CIDR != "" && selection.CIDR != n.CIDR || selection.RouteDomainID != "" && selection.RouteDomainID != n.RouteDomainID) {
				return nil, false
			}
			return &rt.LaunchNetwork{NetworkID: id, Mode: mode, CIDR: n.CIDR, RouteDomainID: n.RouteDomainID}, true
		}
	}
	return nil, false
}

type Sample struct {
	WorkerID             string           `json:"worker_id"`
	ControlEpoch         string           `json:"control_epoch"`
	EnrollmentGeneration uint64           `json:"enrollment_generation"`
	Session              Session          `json:"session"`
	Sequence             int64            `json:"sequence"`
	QueryNonce           string           `json:"query_nonce"`
	Source               string           `json:"source"`
	SampleAge            time.Duration    `json:"sample_age_ns"`
	Reconciled           bool             `json:"reconciled"`
	Budget               Budget           `json:"budget"`
	Pressure             *Pressure        `json:"pressure,omitempty"`
	Profiles             []RuntimeProfile `json:"profiles"`
}

// Query holds the control plane's own send and receive times for its nonce.
type Query struct {
	Nonce       string
	StartedAt   time.Time
	CompletedAt time.Time
}

func (s Sample) Validate(q Query, now time.Time) error {
	roundTrip := q.CompletedAt.Sub(q.StartedAt)
	if q.Nonce == "" || s.QueryNonce != q.Nonce || q.StartedAt.IsZero() || q.CompletedAt.IsZero() ||
		roundTrip < 0 || roundTrip > MaxQueryDuration || q.CompletedAt.After(now) ||
		s.SampleAge < 0 || s.SampleAge > DefaultSampleAge ||
		now.Sub(q.CompletedAt)+roundTrip+s.SampleAge > DefaultSampleAge {
		return errors.New("missing or stale Worker budget query evidence")
	}
	if s.WorkerID == "" || s.ControlEpoch == "" || !s.Session.Valid() || s.Sequence <= 0 ||
		s.Source != SourceWorkerBudget {
		return errors.New("invalid Worker budget sample")
	}
	if err := s.Budget.Validate(); err != nil {
		return err
	}
	if s.Pressure != nil && (s.Pressure.AvailableMemoryMiB < 0 || s.Pressure.DiskFreeBytes < 0) {
		return errors.New("invalid Worker pressure sample")
	}
	profiles := make(map[string]bool, len(s.Profiles))
	for _, p := range s.Profiles {
		if p.RuntimeInstanceID == "" || p.LocalInstanceID == "" || p.BundleID == "" ||
			(p.Ready && (p.RuntimeProcessID == "" || p.Architecture == "" || p.Hypervisor == "")) ||
			profiles[p.RuntimeInstanceID] {
			return errors.New("invalid or duplicate Worker Runtime profile")
		}
		profiles[p.RuntimeInstanceID] = true
	}
	return nil
}

// Request combines caller intent and placement requirements derived by the
// platform. EligibleRuntimeIDs is nil when there is no additional route filter.
type Request struct {
	NetworkID           string        `json:"network_id,omitempty"`
	NeedsDefaultNetwork bool          `json:"needs_default_network,omitempty"`
	Mode                string        `json:"mode"`
	WorkerID            string        `json:"worker_id,omitempty"`
	OwnerWorkerID       string        `json:"-"`
	RuntimeInstanceID   string        `json:"runtime_instance_id,omitempty"`
	BundleID            string        `json:"bundle_id,omitempty"`
	Reader              string        `json:"reader,omitempty"`
	Architecture        string        `json:"architecture,omitempty"`
	Hypervisor          string        `json:"hypervisor,omitempty"`
	Capabilities        []string      `json:"capabilities,omitempty"`
	ArtifactDigest      string        `json:"artifact_digest,omitempty"`
	Resources           Resources     `json:"resources"`
	Headroom            Resources     `json:"headroom"`
	MaxSampleAge        time.Duration `json:"-"`
	EligibleRuntimeIDs  []string      `json:"-"`
	// StorageByRuntimeID holds verified writable capacities for runtime routes
	// that can report different local disk sizes for the same artifact.
	StorageByRuntimeID map[string]int64 `json:"-"`
}

func (r Request) Validate() error {
	if (r.Mode != Auto && r.Mode != Pinned) || (r.Mode == Pinned) != (r.WorkerID != "") ||
		!r.Resources.Valid() || !r.Headroom.Valid() || r.MaxSampleAge < 0 || r.MaxSampleAge > DefaultSampleAge {
		return errors.New("invalid placement requirements")
	}
	for id, bytes := range r.StorageByRuntimeID {
		if id == "" || bytes <= 0 {
			return errors.New("invalid runtime storage requirement")
		}
	}
	return nil
}

func (r Request) ResourcesFor(runtimeID string) Resources {
	resources := r.Resources
	if bytes, present := r.StorageByRuntimeID[runtimeID]; present {
		resources.StorageBytes = bytes
	}
	return resources
}

const (
	Reserved        = "reserved_not_sent"
	DispatchStarted = "dispatch_started"
	Unknown         = "unknown"
	Admitted        = "admitted"
	Covered         = "covered"
	Rejected        = "terminal_rejected"
	Released        = "released"
)

type Reservation struct {
	OperationID       string    `json:"operation_id"`
	WorkerID          string    `json:"worker_id"`
	RuntimeInstanceID string    `json:"runtime_instance_id"`
	BundleID          string    `json:"bundle_id"`
	ControlEpoch      string    `json:"control_epoch"`
	RequestDigest     string    `json:"request_digest"`
	NativeDigest      string    `json:"native_digest,omitempty"`
	Resources         Resources `json:"resources"`
	Phase             string    `json:"phase"`
	Attempt           int64     `json:"attempt"`
	NativeAttempt     int64     `json:"native_attempt"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type Rejection struct {
	WorkerID          string   `json:"worker_id"`
	RuntimeInstanceID string   `json:"runtime_instance_id,omitempty"`
	Reason            string   `json:"reason"`
	Dimensions        []string `json:"dimensions,omitempty"`
	PressureLevel     string   `json:"pressure_level,omitempty"`
}

var ErrNoCandidate = errors.New("no eligible Worker for placement")

type Rejections struct {
	Candidates []Rejection `json:"candidates"`
}

func (r *Rejections) Error() string {
	return fmt.Sprintf("%s (%d candidate exclusions)", ErrNoCandidate, len(r.Candidates))
}
func (r *Rejections) Unwrap() error { return ErrNoCandidate }

func (r *Rejections) Throttled() bool {
	return slices.ContainsFunc(r.Candidates, func(c Rejection) bool {
		return c.Reason == "pressure_throttled" || c.Reason == "physical_memory_headroom"
	})
}

// Score is the sum of the fractions of local budget left after placement,
// including headroom and holds. Lower values consolidate where capacity permits.
func Score(capacity, after Resources) float64 {
	fraction := func(remainder, total int64) float64 {
		if total == 0 {
			return 0
		}
		return float64(remainder) / float64(total)
	}
	return fraction(after.VCPUs, capacity.VCPUs) + fraction(after.MemoryMiB, capacity.MemoryMiB) +
		fraction(after.StorageBytes, capacity.StorageBytes) + fraction(after.HeavySlots, capacity.HeavySlots)
}

func (r Request) ProfileRejection(p RuntimeProfile) string {
	switch {
	case !p.Ready:
		return "runtime_not_ready"
	case r.NeedsDefaultNetwork && p.DefaultNetwork == "" || r.NetworkID != "" && !slices.ContainsFunc(p.Networks, func(n Network) bool { return n.ID == r.NetworkID }):
		return "network_unavailable"
	case r.Architecture != "" && p.Architecture != r.Architecture,
		r.Hypervisor != "" && p.Hypervisor != r.Hypervisor:
		return "hardware_incompatible"
	case r.BundleID != "" && p.BundleID != r.BundleID:
		return "bundle_incompatible"
	case r.Reader != "" && p.Reader != r.Reader:
		return "reader_incompatible"
	}
	for _, required := range r.Capabilities {
		if !slices.Contains(p.Capabilities, required) {
			return "capability_unavailable"
		}
	}
	if r.ArtifactDigest != "" && !slices.Contains(p.Artifacts, r.ArtifactDigest) {
		return "artifact_unavailable"
	}
	return ""
}

const (
	AdmissionOperation = "local_operation_admission"
	AdmissionRestore   = "local_restore_admission"
)

type Admission struct {
	OperationID          string
	Attempt              int64
	WorkerID             string
	RuntimeInstanceID    string
	BundleID             string
	ControlEpoch         string
	EnrollmentGeneration uint64
	NativeDigest         string
	Kind                 string
	ReceiptID            string
	Session              Session
	// The gateway reads its current sequence after confirming the durable
	// admission and before starting the covering Worker budget query.
	ConfirmedThroughSequence int64
}
