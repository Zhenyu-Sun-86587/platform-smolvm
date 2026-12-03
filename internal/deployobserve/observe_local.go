//go:build linux && cgo

package deployobserve

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
)

// Observe reads the named VM's local install evidence. The caller selects the VM
// explicitly and provides the paths from validated deployment configuration.
func Observe(ctx context.Context, target Target) (Observation, error) {
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	if target.Role != "control" && target.Role != "worker" && target.Role != "proxy" {
		return Observation{}, errors.New("invalid target role")
	}
	o := Observation{TargetFingerprint: Fingerprint(target)}
	p := target.Paths
	for _, item := range []struct {
		kind, path string
		directory  bool
	}{
		{"root", p.Root, true}, {"config", p.Config, false}, {"data", p.Data, true},
		{"unit_dir", p.UnitDir, true}, {"bundle_history", p.BundleHistory, true}, {"backups", p.Backups, true},
	} {
		if item.path != "" {
			o.Paths = append(o.Paths, observePath(item.kind, item.path, item.directory))
		}
	}
	artifacts := slices.Clone(target.Artifacts)
	slices.SortFunc(artifacts, func(a, b Artifact) int { return strings.Compare(a.ID, b.ID) })
	for _, artifact := range artifacts {
		path := observePath("artifact", artifact.Path, false)
		path.ID = artifact.ID
		o.Paths = append(o.Paths, path)
	}
	o.Install = observeInstall(p.InstallState, p.Root)
	o.Lock = observeLock(p.Lock)
	for _, name := range sorted(target.Units) {
		o.Units = append(o.Units, observeUnit(ctx, p.UnitDir, name))
	}
	if target.Bundle.Manifest != "" {
		o.Bundle = observeBundle(ctx, target.Bundle.Manifest, &target.Bundle, false)
	}
	arch := Evidence{State: Present}
	if runtime.GOARCH != "amd64" {
		arch = Evidence{Mismatch, "managed VM requires Linux x86-64"}
	}
	o.Capabilities = []Capability{{Evidence: arch, ID: "architecture", Value: runtime.GOOS + "/" + runtime.GOARCH}}
	if target.Role == "worker" && target.Worker != nil {
		if len(target.Worker.OverlayDomains) != 0 && target.Worker.OverlayConfig != "" {
			o.Paths = append(o.Paths, observePath("overlay_config", target.Worker.OverlayConfig, false))
		}
		o.Capabilities = append(o.Capabilities, observeWorker(ctx, target.ID, target.Worker, o.Bundle.requiredKVM)...)
		o.Capabilities = append(o.Capabilities, observeWorkerFeatures(ctx, target.Worker, o.Bundle)...)
		if target.CatalogWAL {
			o.WorkerBroker = observeWorkerBroker(ctx, p.Data, target.Bundle.Digest)
		}
	}
	o.observeReaders(ctx, target)
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	return o, nil
}
