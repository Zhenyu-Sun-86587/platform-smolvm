package customsmolvm

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"

	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

// Self-host bundles created without managed-acceptance metadata can report
// unknown even for operations exercised on that exact build. Qualify by the
// content digest (including the guest kernel and libraries), never by version.
//
//go:embed qualifications/*.json
var localQualifications embed.FS

type localQualification struct {
	WorkerDigest string            `json:"worker_executable_sha256"`
	Capabilities map[string]string `json:"capabilities"`
}

func loadLocalQualification(bundle string) (*localQualification, error) {
	if !validDigest(bundle) {
		return nil, nil
	}
	raw, err := localQualifications.ReadFile("qualifications/" + strings.TrimPrefix(bundle, "sha256:") + ".json")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var q localQualification
	if err := json.Unmarshal(raw, &q); err != nil {
		return nil, err
	}
	return &q, nil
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
	if q == nil || h.BundleDigest != a.route.Bundle || !validDigest(q.WorkerDigest) || worker.State != "ready" || worker.ExecutableDigest != q.WorkerDigest || !systemBootCapability(h).Supported {
		return
	}
	for key, profile := range q.Capabilities {
		// A qualified implementation still needs its configured network and
		// the underlying contracts to be available on the current route.
		if strings.HasPrefix(key, "network.") && len(a.route.PrivateNetworks) == 0 {
			continue
		}
		if key == "state.clone_ready" && !rt.VerifiedForkProfile(h.Capabilities["state.independent_fork"]) {
			continue
		}
		if (key == "storage.multidisk_capture" || key == "network.tap_restore") && !statePointCapability(h, rt.VMRestore).Supported {
			continue
		}
		c, advertised := h.Capabilities[key]
		// The legacy Serve advertised stop only in per-execution inventory.
		legacyStop := !advertised && key == "lifecycle.stop" && a.NativeStopContract()
		if legacyStop || c.Status == "unknown" && c.ReasonCode == "CAPABILITY_NOT_VERIFIED" {
			h.Capabilities[key] = rt.Capability{Status: "supported", Supported: true, VerifiedProfile: profile, ContractVersion: 1}
		}
	}
}
