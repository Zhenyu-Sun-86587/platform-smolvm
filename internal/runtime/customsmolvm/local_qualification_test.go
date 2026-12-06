package customsmolvm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

func TestQualifiedLocalCapabilities(t *testing.T) {
	bundle := "sha256:" + strings.Repeat("1", 64)
	workerDigest := "sha256:" + strings.Repeat("a", 64)
	record := SelfHostQualification{Schema: "SelfHostQualification/1", BundleDigest: bundle, WorkerDigest: workerDigest,
		PlatformDigest: bundle, RootArchive: bundle, RootDisk: bundle, Checks: map[string]string{
			"fork-repeat-standby": bundle, "packet-native": bundle, "volume-checkpoint": bundle,
		}}
	path := filepath.Join(t.TempDir(), SelfHostQualificationFile)
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatal(err)
	}
	q, err := ReadSelfHostQualification(path)
	if err != nil {
		t.Fatal(err)
	}
	a := &Adapter{route: Route{Bundle: bundle, PrivateNetworks: []PrivateNetwork{{ID: "private"}}}, qualification: &q}
	supported := func(profile string) rt.Capability {
		return rt.Capability{Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: profile}
	}
	unknown := rt.Capability{Status: "unknown", ReasonCode: "CAPABILITY_NOT_VERIFIED"}
	caps := map[string]rt.Capability{
		rt.KernelCowLaunchCapability: {Status: "unsupported", ReasonCode: "WORKER_KERNEL_COW_UNAVAILABLE"},
		rt.SystemBootCapability:      supported(rt.SystemBootProfile),
		"state.restore":              supported("managed-block-v1"),
		"state.checkpoint":           supported("managed-block-v1"),
		"state.independent_fork":     supported(rt.NativeForkProfile),
	}
	keys := []string{"network.native", "network.tap", "network.tap_restore", "state.clone_ready", "storage.block_attach", "storage.multidisk_capture", "lifecycle.standby", "lifecycle.standby_wake"}
	unmeasured := []string{rt.LiveComputeGrowthCapability, "network.fixed_internal", "network.native_reidentity"}
	for _, key := range append(append([]string{}, keys...), unmeasured...) {
		caps[key] = unknown
	}
	h := Handshake{BundleDigest: bundle, Capabilities: caps}
	health := workerclient.Health{State: "ready", ExecutableDigest: "sha256:" + strings.Repeat("b", 64)}
	a.applyLocalQualification(h, health)
	if caps["network.tap"].Supported {
		t.Fatal("different Worker qualified")
	}
	health.ExecutableDigest = workerDigest
	a.applyLocalQualification(Handshake{BundleDigest: workerDigest, Capabilities: caps}, health)
	if caps["network.tap"].Supported {
		t.Fatal("different Bundle qualified")
	}
	a.applyLocalQualification(h, health)
	for _, key := range keys {
		c := caps[key]
		if c.Status != "supported" || !c.Supported || c.ContractVersion != 1 || c.VerifiedProfile == "" {
			t.Fatal(key, c)
		}
	}
	for _, key := range unmeasured {
		if caps[key].Status != "unknown" {
			t.Fatal("unmeasured capability was promoted", key, caps[key])
		}
	}
	caps["storage.block_attach"] = rt.Capability{Status: "unsupported", ReasonCode: "disabled"}
	caps["network.native"] = unknown
	a.route.PrivateNetworks = nil
	a.applyLocalQualification(h, health)
	if caps["network.native"].Supported || caps["storage.block_attach"].ReasonCode != "disabled" {
		t.Fatal(caps)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "packet-native", "unmeasured-network", 1)), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSelfHostQualification(path); err == nil {
		t.Fatal("unrecognized check qualified")
	}
}
