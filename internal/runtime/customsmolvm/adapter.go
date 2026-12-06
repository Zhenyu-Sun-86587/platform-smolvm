package customsmolvm

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"time"

	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/smolvm"
)

// Route pins a particular Serve installation and its installed bundle.
type Route struct {
	InstanceID       string `yaml:"instance_id"`
	Bundle           string `yaml:"bundle_digest"`
	Reader           string `yaml:"state_reader_id"`
	Socket           string
	WorkerSocket     string           `yaml:"worker_socket,omitempty"`
	GuestRelayDir    string           `yaml:"guest_relay_dir,omitempty"`
	PrivateNetworks  []PrivateNetwork `yaml:"private_networks,omitempty"`
	DefaultNetworkID string           `yaml:"default_network_id,omitempty"`
	Manifest         string
}

func (r Route) Key() rt.BundleRoute {
	return rt.BundleRoute{WorkerID: rt.LocalWorkerID, InstanceID: r.InstanceID, BundleID: r.Bundle, LocalInstanceID: r.InstanceID}
}

func (r Route) Validate() error {
	if !identifier.MatchString(r.InstanceID) {
		return fmt.Errorf("%w: invalid Serve runtime instance ID", rt.ErrInvalid)
	}
	if r.WorkerSocket != "" {
		if r.WorkerSocket == r.Socket {
			return fmt.Errorf("%w: Worker and Serve require separate sockets", rt.ErrInvalid)
		}
		if err := validateEndpoint(r.WorkerSocket, r.Bundle, r.Reader); err != nil {
			return err
		}
	}
	if r.GuestRelayDir != "" && (r.WorkerSocket == "" || !filepath.IsAbs(r.GuestRelayDir) || filepath.Clean(r.GuestRelayDir) != r.GuestRelayDir) {
		return fmt.Errorf("%w: Guest relay needs a Worker and a canonical directory", rt.ErrInvalid)
	}
	if err := r.validatePrivateNetworks(); err != nil {
		return err
	}
	return validateEndpoint(r.Socket, r.Bundle, r.Reader)
}

type Adapter struct {
	rt.UnsupportedOperations
	route                 Route
	qualification         *SelfHostQualification
	legacyLifecycle       bool
	measuredSystemRestore bool
	scopedRelease         bool
	authorized            authorizedRelease
}

func (a *Adapter) WorkerSocket() string { return a.route.WorkerSocket }

func (a *Adapter) LifecycleWorkerSocket() string {
	if a.legacyLifecycle || a.authorized.lifecycle {
		return a.WorkerSocket()
	}
	return ""
}

func (a *Adapter) NativeStopContract() bool {
	return a.legacyLifecycle || a.authorized.lifecycle
}

func (a *Adapter) NativeStandbyContract() bool {
	return !a.scopedRelease || a.authorized.lifecycle
}

func (a *Adapter) Admit(kind string) error {
	if kind == "configure" && a.LifecycleWorkerSocket() != "" {
		return nil
	}
	if (a.legacyLifecycle || a.authorized.taskDelete) && (kind == "delete" || kind == "task_start" || kind == "task_cancel") {
		return nil
	}
	if a.WorkerSocket() != "" {
		switch kind {
		case "service_create", "service_update", "service_delete", rt.VMSnapshotDelete:
			return nil
		}
	}
	return &rt.Error{Code: "NOT_SUPPORTED", Message: "runtime operation requires native dispatch and Worker admission"}
}

var _ rt.Adapter = (*Adapter)(nil)

func New(route Route) (*Adapter, error) {
	if err := route.Validate(); err != nil {
		return nil, err
	}
	a := &Adapter{route: route}
	if route.Manifest != "" && route.WorkerSocket != "" {
		raw, err := route.LoadManifest()
		if err != nil {
			return nil, err
		}
		var manifest struct {
			Contracts struct {
				Policy     int `json:"lifecycle_policy"`
				StatePoint int `json:"managed_statepoint"`
				Scoped     int `json:"managed_authorized_scope"`
			}
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return nil, err
		}
		a.legacyLifecycle = manifest.Contracts.Policy == 1
		a.scopedRelease = manifest.Contracts.Scoped == 1
		a.measuredSystemRestore = a.legacyLifecycle && manifest.Contracts.StatePoint == 1
		if a.legacyLifecycle && filepath.Base(filepath.Dir(route.Manifest)) == "runtime" {
			path := filepath.Join(filepath.Dir(route.Manifest), "..", "lib", SelfHostQualificationFile)
			if q, err := ReadSelfHostQualification(path); err == nil && q.BundleDigest == route.Bundle {
				a.qualification = &q
			}
		}
		if a.scopedRelease {
			if a.legacyLifecycle {
				return nil, fmt.Errorf("scoped Runtime Bundle has a conflicting historical lifecycle contract")
			}
			a.authorized, err = route.readAuthorizedRelease(raw)
			if err != nil {
				return nil, err
			}
			a.measuredSystemRestore = a.authorized.systemRestore
		}
	}
	return a, nil
}

func (a *Adapter) connect(ctx context.Context) (*http.Client, Handshake, error) {
	endpoint := dialEndpoint(a.route.Socket)
	h, err := probe(ctx, endpoint, a.route.Bundle, a.route.Reader)
	if err == nil && h.RuntimeInstanceID != a.route.InstanceID {
		err = fmt.Errorf("%w: Serve runtime instance differs from the registered instance", rt.ErrUnsupported)
	}
	if err != nil {
		endpoint.CloseIdleConnections()
		return nil, Handshake{}, err
	}
	if a.authorized.lifecycle && systemBootCapability(h).Supported {
		capability := rt.Capability{Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: "managed-parked-v1"}
		setMeasuredCapability(h.Capabilities, "lifecycle.standby", capability)
		setMeasuredCapability(h.Capabilities, "lifecycle.standby_wake", capability)
		capability.VerifiedProfile = rt.SystemBootProfile
		setMeasuredCapability(h.Capabilities, "lifecycle.stop", capability)
	}
	if a.authorized.rollback && h.Capabilities["state.checkpoint"].Supported && h.Capabilities["state.restore"].Supported {
		setMeasuredCapability(h.Capabilities, "state.rollback", rt.Capability{
			Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: "managed-block-v1",
		})
	}
	return endpoint, h, nil
}

func (a *Adapter) read(ctx context.Context, path string, target any) (Handshake, error) {
	endpoint, h, err := a.connect(ctx)
	if err != nil {
		return h, err
	}
	defer endpoint.CloseIdleConnections()
	return h, get(ctx, endpoint, path, target)
}

func (a *Adapter) postOperation(ctx context.Context, path string, body any, opID string, check func(*http.Client, Handshake) error, mapErr func(error) error, uncertainReceipt bool) (OperationReceipt, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return OperationReceipt{}, err
	}
	endpoint, handshake, err := a.connect(ctx)
	if err != nil {
		return OperationReceipt{}, err
	}
	defer endpoint.CloseIdleConnections()
	if check != nil {
		if err := check(endpoint, handshake); err != nil {
			return OperationReceipt{}, err
		}
	}
	var receipt OperationReceipt
	if err := exchange(ctx, endpoint, http.MethodPost, path, payload, &receipt); err != nil {
		if mapErr != nil {
			err = mapErr(err)
		}
		return OperationReceipt{}, err
	}
	if err := validateReceipt(receipt, a.route.Bundle, opID); err != nil {
		if uncertainReceipt {
			return OperationReceipt{}, fmt.Errorf("%w: %v", rt.ErrUncertain, err)
		}
		return OperationReceipt{}, err
	}
	return receipt, nil
}

func (a *Adapter) Health(ctx context.Context) (rt.Health, error) {
	var health rt.Health
	_, err := a.read(ctx, "/health", &health)
	return health, err
}

func (a *Adapter) Ready(ctx context.Context) error {
	_, err := a.read(ctx, "/readyz", nil)
	return err
}

func (a *Adapter) Observe(ctx context.Context, name string) (rt.Observation, error) {
	if err := smolvm.ValidateName(name); err != nil {
		return rt.Observation{}, err
	}
	endpoint, handshake, err := a.connect(ctx)
	if err != nil {
		return rt.Observation{}, err
	}
	defer endpoint.CloseIdleConnections()
	var raw json.RawMessage
	if err := get(ctx, endpoint, "/api/v1/machines/"+name, &raw); err != nil {
		return rt.Observation{Name: name, State: rt.StateUnknown, ObservedAt: time.Now().UTC()}, err
	}
	observation, err := smolvm.DecodeObservation(raw, name)
	observation.Capabilities = handshake.Capabilities
	return observation, err
}

func (a *Adapter) QueryOperation(ctx context.Context, id string) (OperationReceipt, error) {
	if !identifier.MatchString(id) {
		return OperationReceipt{}, fmt.Errorf("%w: invalid operation ID", rt.ErrInvalid)
	}
	endpoint, handshake, err := a.connect(ctx)
	if err != nil {
		return OperationReceipt{}, err
	}
	defer endpoint.CloseIdleConnections()
	receipt, err := queryOperation(ctx, endpoint, a.route.Bundle, id)
	if proof := receipt.LaunchObservation; proof != nil {
		proof.RuntimeCapabilities = handshake.Capabilities
	}
	for i := range receipt.ChildReady {
		receipt.ChildReady[i].Observation.RuntimeCapabilities = handshake.Capabilities
	}
	return receipt, err
}

// RuntimeStatus observes the exact registered Serve over one verified connection.
// A missing version does not invalidate a successful readiness check.
func (a *Adapter) RuntimeStatus(ctx context.Context) (rt.Health, map[string]rt.Capability, error) {
	endpoint, handshake, err := a.connect(ctx)
	if err != nil {
		return rt.Health{}, nil, err
	}
	defer endpoint.CloseIdleConnections()
	if err := get(ctx, endpoint, "/readyz", nil); err != nil {
		return rt.Health{}, nil, err
	}
	var health rt.Health
	_ = get(ctx, endpoint, "/health", &health)
	a.qualifyLocal(ctx, handshake)
	return health, a.reportedCapabilities(handshake), nil
}

// Report what this route can provide. The handshake authorizes runtime features,
// while the pinned release can further restrict the platform dispatch contract.
func (a *Adapter) reportedCapabilities(h Handshake) map[string]rt.Capability {
	caps := maps.Clone(h.Capabilities)
	profiles := launchProfiles(h)
	system, err := a.manifestSystemBoot()
	if err != nil || !system {
		c := rt.Capability{Status: "unsupported", ReasonCode: "BUNDLE_BOOT_PROFILE_UNAVAILABLE"}
		if err != nil {
			c = rt.Capability{Status: "unknown", ReasonCode: "BUNDLE_MANIFEST_UNVERIFIED"}
		}
		profiles = rt.SystemLaunchProfiles{Boot: c, Growth: c, KernelCow: c}
	}
	for key, profile := range map[string]rt.Capability{
		rt.SystemBootCapability: profiles.Boot, rt.LiveComputeGrowthCapability: profiles.Growth,
		rt.KernelCowLaunchCapability: profiles.KernelCow,
	} {
		if caps[key].Status != "unsupported" {
			caps[key] = profile
		}
	}

	for _, kind := range []string{rt.Standby, rt.Wake, "stop"} {
		key := rt.NativePowerCapability(kind)
		if caps[key].Status == "unsupported" {
			continue
		}
		if kind == "stop" && !a.NativeStopContract() || kind != "stop" && !a.NativeStandbyContract() {
			caps[key] = rt.Capability{Status: "unsupported", ReasonCode: "BUNDLE_LIFECYCLE_CONTRACT_UNAVAILABLE"}
		}
	}
	// The public Live Fork dispatches independent_fork and verifies its children.
	if fork := caps[rt.FullStateOperationCapability(rt.IndependentFork)]; rt.VerifiedForkProfile(fork) {
		setMeasuredCapability(caps, "state.live_fork", fork)
	}
	if restore := statePointCapability(h, rt.VMRestore); profiles.Boot.Supported && restore.Supported && a.measuredSystemRestore {
		setMeasuredCapability(caps, "boot.system_state_restore", restore)
	}
	for key := range rt.FullStateCapabilities(false) {
		if _, advertised := caps[key]; !advertised {
			switch key {
			case rt.NativePowerCapability(rt.Standby), rt.NativePowerCapability(rt.Wake), rt.NativePowerCapability("stop"):
				// Older Serve versions leave these to per-execution inventory.
			case "network.native_reidentity":
				// The private-network release measures restore at the same address.
				caps[key] = rt.Capability{Status: "unknown", ReasonCode: "CAPABILITY_NOT_VERIFIED"}
			default:
				caps[key] = rt.Capability{Status: "unsupported", ReasonCode: "RUNTIME_CAPABILITY_NOT_ADVERTISED"}
			}
		}
	}
	return caps
}

func setMeasuredCapability(caps map[string]rt.Capability, key string, measured rt.Capability) {
	if c := caps[key]; c.Status == "" || c.Status == "unknown" {
		caps[key] = measured
	}
}
