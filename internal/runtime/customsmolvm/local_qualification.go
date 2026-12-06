package customsmolvm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

// Keep measured release metadata outside RuntimeBundle/1. Adding a receipt
// must not change the identity of existing executions or saved state.
const SelfHostQualificationFile = "selfhost-qualification.json"

var errInvalidSelfHostQualification = errors.New("invalid self-host qualification record")

type SelfHostQualification struct {
	Schema         string            `json:"schema"`
	BundleDigest   string            `json:"bundle_digest"`
	WorkerDigest   string            `json:"worker_executable_sha256"`
	PlatformDigest string            `json:"platformd_sha256"`
	RootArchive    string            `json:"system_archive_sha256"`
	RootDisk       string            `json:"system_disk_sha256"`
	Checks         map[string]string `json:"checks"`
}

// A report can only enable capabilities whose named fixtures it passed.
var selfHostChecks = map[string]map[string]string{
	"fork-repeat-standby": {"lifecycle.standby": "managed-parked-v1", "lifecycle.standby_wake": "managed-parked-v1", "state.clone_ready": "managed-parked-v1"},
	"system-lifecycle":    {"lifecycle.stop": rt.SystemBootProfile, "lifecycle.standby": "managed-parked-v1", "lifecycle.standby_wake": "managed-parked-v1"},
	"volume-checkpoint":   {"storage.block_attach": "managed-block-v1", "storage.multidisk_capture": "managed-block-v1"},
	"packet-native":       {"network.native": "managed-private-system-v1", "network.tap": "managed-private-system-v1", "network.tap_restore": "managed-private-system-v1"},
	"packet-fixed":        {"network.fixed_internal": "managed-private-system-v1", "network.tap": "managed-private-system-v1", "network.tap_restore": "managed-private-system-v1"},
}

func ReadSelfHostQualification(path string) (SelfHostQualification, error) {
	var q SelfHostQualification
	f, err := os.Open(path)
	if err != nil {
		return q, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return q, err
	}
	if len(raw) > 4096 || json.Unmarshal(raw, &q) != nil || q.Schema != "SelfHostQualification/1" || len(q.Checks) == 0 ||
		!validDigest(q.BundleDigest) || !validDigest(q.WorkerDigest) || !validDigest(q.PlatformDigest) ||
		!validDigest(q.RootArchive) || !validDigest(q.RootDisk) {
		return q, errInvalidSelfHostQualification
	}
	for check, digest := range q.Checks {
		if !validDigest(digest) || selfHostChecks[check] == nil {
			return q, errInvalidSelfHostQualification
		}
	}
	return q, nil
}

func (a *Adapter) qualifyLocal(ctx context.Context, h Handshake) {
	if a.qualification == nil || !systemBootCapability(h).Supported {
		return
	}
	worker := workerclient.Client{Socket: a.WorkerSocket(), Bundle: a.route.Bundle}
	health, err := worker.Health(ctx)
	if err == nil {
		a.applyLocalQualification(h, health)
	}
}

func (a *Adapter) applyLocalQualification(h Handshake, worker workerclient.Health) {
	q := a.qualification
	if q == nil || h.BundleDigest != q.BundleDigest || q.BundleDigest != a.route.Bundle || worker.State != "ready" || worker.ExecutableDigest != q.WorkerDigest || !systemBootCapability(h).Supported {
		return
	}
	for check := range q.Checks {
		for key, profile := range selfHostChecks[check] {
			a.applyQualifiedCapability(h, key, profile)
		}
	}
}

func (a *Adapter) applyQualifiedCapability(h Handshake, key, profile string) {
	// A qualified implementation still needs its configured network and
	// the underlying contracts to be available on the current route.
	if strings.HasPrefix(key, "network.") && len(a.route.PrivateNetworks) == 0 {
		return
	}
	if key == "state.clone_ready" && !rt.VerifiedForkProfile(h.Capabilities["state.independent_fork"]) {
		return
	}
	if (key == "storage.multidisk_capture" || key == "network.tap_restore") && !statePointCapability(h, rt.VMRestore).Supported {
		return
	}
	c, advertised := h.Capabilities[key]
	// The legacy Serve advertised stop only in per-execution inventory.
	legacyStop := !advertised && key == "lifecycle.stop" && a.NativeStopContract()
	if legacyStop || c.Status == "unknown" && c.ReasonCode == "CAPABILITY_NOT_VERIFIED" {
		h.Capabilities[key] = rt.Capability{Status: "supported", Supported: true, VerifiedProfile: profile, ContractVersion: 1}
	}
}
