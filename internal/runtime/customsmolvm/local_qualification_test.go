package customsmolvm

import (
	"strings"
	"testing"

	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

func TestQualifiedLocalCapabilities(t *testing.T) {
	const bundle = "sha256:eff2743ae4757e362ffa352474b1c2319e9493e27082844190771b0702f3fa90"
	q, err := loadLocalQualification(bundle)
	if err != nil || q == nil {
		t.Fatal(q, err)
	}
	a := &Adapter{route: Route{Bundle: bundle, PrivateNetworks: []PrivateNetwork{{ID: "private"}}}, qualification: q}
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
	keys := []string{rt.LiveComputeGrowthCapability, "network.fixed_internal", "network.native", "network.native_reidentity", "network.tap", "network.tap_restore", "state.clone_ready", "storage.block_attach", "storage.multidisk_capture"}
	for _, key := range keys {
		caps[key] = unknown
	}
	h := Handshake{BundleDigest: bundle, Capabilities: caps}
	health := workerclient.Health{State: "ready", ExecutableDigest: "sha256:" + strings.Repeat("b", 64)}
	a.applyLocalQualification(h, health)
	if caps["network.tap"].Supported {
		t.Fatal("different Worker qualified")
	}
	health.ExecutableDigest = q.WorkerDigest
	a.applyLocalQualification(h, health)
	for _, key := range keys {
		c := caps[key]
		if c.Status != "supported" || !c.Supported || c.ContractVersion != 1 || c.VerifiedProfile == "" {
			t.Fatal(key, c)
		}
	}
	if launch := launchProfiles(h); !launch.Growth.Supported || launch.KernelCow.Status != "unsupported" {
		t.Fatal(launch)
	}
	caps["storage.block_attach"] = rt.Capability{Status: "unsupported", ReasonCode: "disabled"}
	caps["network.native"] = unknown
	a.route.PrivateNetworks = nil
	a.applyLocalQualification(h, health)
	if caps["network.native"].Supported || caps["storage.block_attach"].ReasonCode != "disabled" {
		t.Fatal(caps)
	}
	if other, err := loadLocalQualification("sha256:" + strings.Repeat("2", 64)); err != nil || other != nil {
		t.Fatal(other, err)
	}
}
