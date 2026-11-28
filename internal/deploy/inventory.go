package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

type Selection struct {
	TargetIDs []string
	Roles     []Role
}

type Inventory struct {
	Format            int               `json:"format"`
	ConfigDigest      string            `json:"config_digest"`
	InstallRevision   string            `json:"install_revision"`
	Complete          bool              `json:"complete"`
	ClusterLock       ClusterLock       `json:"cluster_lock"`
	RestrictedBundles []string          `json:"restricted_bundles,omitempty"`
	Targets           []InventoryTarget `json:"targets"`
	Findings          []Finding         `json:"findings"`
}

type ClusterLock struct {
	TargetID string `json:"target_id"`
	LockObservation
}

type InventoryTarget struct {
	Desired  Target      `json:"desired"`
	Observed Observation `json:"observed"`
}

type InputError struct{ Message string }

func (e InputError) Error() string { return e.Message }

func selectTargets(config Config, selection Selection) ([]Target, error) {
	for _, id := range selection.TargetIDs {
		if !slices.ContainsFunc(config.Targets, func(t Target) bool { return t.ID == id }) {
			return nil, InputError{"--target must identify a configured target"}
		}
	}
	for _, role := range selection.Roles {
		if role != Control && role != Worker && role != Proxy {
			return nil, InputError{"--role expects control, worker or proxy"}
		}
	}
	var selected []Target
	for _, t := range config.Targets {
		if (len(selection.TargetIDs) == 0 || slices.Contains(selection.TargetIDs, t.ID)) &&
			(len(selection.Roles) == 0 || slices.Contains(selection.Roles, t.Role)) {
			selected = append(selected, t)
		}
	}
	if len(selected) == 0 {
		return nil, InputError{"deployment selection matches no configured target"}
	}
	return selected, nil
}

func BuildInventory(ctx context.Context, config Config, selection Selection, observer Observer) (Inventory, error) {
	config, err := normalizeConfig(config)
	if err != nil {
		return Inventory{}, InputError{err.Error()}
	}
	return buildInventory(ctx, config, selection, observer)
}

func buildInventory(ctx context.Context, config Config, selection Selection, observer Observer) (Inventory, error) {
	selected, err := selectTargets(config, selection)
	if err != nil {
		return Inventory{}, err
	}
	configDigest, err := digestJSON(config)
	if err != nil {
		return Inventory{}, err
	}
	result := Inventory{Format: Format, ConfigDigest: configDigest, InstallRevision: config.InstallRevision,
		Complete: true, Targets: make([]InventoryTarget, 0, len(selected)), Findings: []Finding{}}
	for _, target := range selected {
		item, err := collect(ctx, config, target, observer)
		if err != nil {
			return Inventory{}, err
		}
		result.Targets = append(result.Targets, InventoryTarget{Desired: target, Observed: item})
		result.Findings = append(result.Findings, item.Findings...)
		result.addBundleRestrictions(item.Readers)
		if target.ID == config.LockTarget {
			result.ClusterLock = ClusterLock{TargetID: target.ID, LockObservation: item.Lock}
		}
	}
	if result.ClusterLock.TargetID == "" {
		index := slices.IndexFunc(config.Targets, func(t Target) bool { return t.ID == config.LockTarget })
		target := config.Targets[index]
		item, err := collect(ctx, config, target, observer)
		if err != nil {
			return Inventory{}, err
		}
		result.ClusterLock = ClusterLock{TargetID: target.ID, LockObservation: item.Lock}
		result.addBundleRestrictions(item.Readers)
	}
	if result.ClusterLock.State == Unknown {
		result.Findings = append(result.Findings, Finding{"cluster_lock_unknown", SeverityUnknown, config.LockTarget,
			result.ClusterLock.Path, "Inspect the cluster installation lock on its configured target."})
	}
	if result.ClusterLock.Held {
		result.Findings = append(result.Findings, Finding{"cluster_install_lock_held", SeverityBlocker, config.LockTarget,
			result.ClusterLock.Path, "The cluster installation lock is held by another operation."})
	}
	if result.ClusterLock.State == Mismatch {
		result.Findings = append(result.Findings, Finding{"cluster_lock_mismatch", SeverityBlocker, config.LockTarget,
			result.ClusterLock.Path, "The cluster installation lock path has unexpected contents or type."})
	}
	result.Findings = sortFindings(result.Findings)
	slices.Sort(result.RestrictedBundles)
	result.RestrictedBundles = slices.Compact(result.RestrictedBundles)
	result.Complete = !slices.ContainsFunc(result.Findings, func(f Finding) bool { return f.Severity == SeverityUnknown })
	return result, nil
}

func (i *Inventory) addBundleRestrictions(readers []ReaderObservation) {
	for _, reader := range readers {
		if !digestPattern.MatchString(reader.Digest) {
			continue
		}
		switch reader.Security {
		case "", "unregistered", "unknown", "ready", "active", "legacy-allowed":
		default:
			i.RestrictedBundles = append(i.RestrictedBundles, reader.Digest)
		}
	}
}

func collect(ctx context.Context, config Config, target Target, observer Observer) (Observation, error) {
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	item := Observation{}
	switch {
	case observer == nil:
		item.Findings = observationUnavailable(target, "Supply recorded observations or explicitly select a local VM for read-only inspection.")
	default:
		observed, err := observer.Observe(ctx, config, target)
		if ctx.Err() != nil {
			return Observation{}, ctx.Err()
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Observation{}, err
		}
		if err != nil {
			item.Findings = observationUnavailable(target, "Observation failed or was inaccessible. Verify the selected evidence and its read permissions.")
		} else {
			item = observed
		}
	}
	item.normalize(target)
	return item, nil
}

func observationUnavailable(target Target, message string) []Finding {
	return []Finding{{"observation_unavailable", SeverityUnknown, target.ID, "", message}}
}

func (o *Observation) normalize(t Target) {
	o.Findings = append([]Finding(nil), o.Findings...)
	for i := range o.Findings {
		o.Findings[i].TargetID = t.ID
		switch o.Findings[i].Severity {
		case SeverityBlocker, SeverityWarning, SeverityUnknown:
		default:
			o.Findings[i].Severity = SeverityUnknown
		}
	}
	o.Install.State = observationState(o.Install.State)
	if o.Install.State == Present && !idPattern.MatchString(o.Install.Revision) {
		o.Install.State = Unknown
	}
	o.assess(t, "install_state", t.Paths.InstallState, o.Install.State, o.Install.Detail)
	o.Lock.State = observationState(o.Lock.State)
	if o.Lock.Path != "" && o.Lock.Path != t.Paths.Lock {
		o.Lock.State = Mismatch
	}
	o.Lock.Path = t.Paths.Lock
	o.Lock.Held = o.Lock.State == Present && o.Lock.Held
	o.assess(t, "install_lock", o.Lock.Path, o.Lock.State, o.Lock.Detail)
	if o.Lock.Held {
		o.Findings = append(o.Findings, Finding{"install_lock_held", SeverityBlocker, t.ID, o.Lock.Path, "An installation operation holds this target lock."})
	}

	o.normalizePaths(t)
	o.normalizeUnits(t)
	switch t.Role {
	case Control:
		o.PlatformSchema = o.normalizeSchema(t, o.PlatformSchema, "platform_schema", t.Paths.PlatformDB)
		o.WorkerSchema = nil
	case Worker:
		o.PlatformSchema = nil
		o.WorkerSchema = o.normalizeSchema(t, o.WorkerSchema, "worker_schema", t.Paths.WorkerDB)
	default:
		o.PlatformSchema, o.WorkerSchema = nil, nil
	}
	if t.Bundle != nil {
		o.Bundle.State = observationState(o.Bundle.State)
		if o.Bundle.Path != "" && o.Bundle.Path != t.Bundle.Manifest ||
			o.Bundle.State == Present && (o.Bundle.Digest != t.Bundle.Digest || o.Bundle.ReaderID != t.Bundle.ReaderID) {
			o.Bundle.State = Mismatch
		}
		o.Bundle.Path = t.Bundle.Manifest
		o.assess(t, "runtime_bundle", o.Bundle.Path, o.Bundle.State, o.Bundle.Detail)
	}
	if t.Role == Control || t.Role == Worker || t.Paths.BundleHistory != "" || t.Paths.Backups != "" {
		o.ReaderHistory = observationState(o.ReaderHistory)
		o.ReaderReferencesState = observationState(o.ReaderReferencesState)
		// A newly provisioned role has no prior installation to retire.
		if o.Install.State != Missing || len(o.ReaderReferences) != 0 {
			o.assess(t, "reader_history", t.Paths.BundleHistory, o.ReaderHistory, o.ReaderHistoryDetail)
			o.assess(t, "reader_references", "", o.ReaderReferencesState, o.ReaderReferencesDetail)
			if o.ReaderReferencesState == Missing && o.Install.State == Present {
				o.assess(t, "reader_references", "", Unknown, "Reader references could not be established for the existing installation.")
			}
		}
	}
	o.Readers = sorted(o.Readers, func(a, b ReaderObservation) bool {
		return compareKeys(a.Digest, a.ReaderID, a.Path, a.State, a.Security, a.Detail) < compareKeys(b.Digest, b.ReaderID, b.Path, b.State, b.Security, b.Detail)
	})
	o.ReaderReferences = sorted(o.ReaderReferences, func(a, b ReaderReference) bool {
		return compareKeys(a.BundleDigest, a.ReaderID, a.Kind, a.ID, a.TargetID) < compareKeys(b.BundleDigest, b.ReaderID, b.Kind, b.ID, b.TargetID)
	})
	o.normalizeCapabilities(t)
	o.Findings = sortFindings(o.Findings)
}

func (o *Observation) normalizePaths(t Target) {
	list := o.Paths
	o.Paths = nil
	for _, expected := range managedPaths(t) {
		p := PathObservation{State: Unknown, Path: expected.path, Kind: expected.kind}
		if index := slices.IndexFunc(list, func(p PathObservation) bool { return p.Path == expected.path }); index >= 0 {
			p = list[index]
			p.State = observationState(p.State)
			// Observation kinds may be descriptive labels rather than stat types.
			p.Kind = expected.kind
		}
		if expected.digest != "" && p.State == Present && !digestPattern.MatchString(p.Digest) {
			p.State = Unknown
		}
		o.assess(t, expected.code, p.Path, p.State, p.Detail)
		o.Paths = append(o.Paths, p)
	}
}

func (o *Observation) normalizeUnits(t Target) {
	list := o.Units
	o.Units = nil
	for _, expected := range t.Units {
		u := UnitObservation{State: Unknown, Name: expected.Name}
		if index := slices.IndexFunc(list, func(u UnitObservation) bool { return u.Name == expected.Name }); index >= 0 {
			u = list[index]
			u.State = observationState(u.State)
		}
		if expected.Digest != "" && u.State == Present && !digestPattern.MatchString(u.Digest) {
			u.State = Unknown
		}
		o.assess(t, "systemd_unit", expected.Name, u.State, u.Detail)
		o.Units = append(o.Units, u)
	}
}

func (o *Observation) normalizeSchema(t Target, raw *SchemaObservation, name, path string) *SchemaObservation {
	s := SchemaObservation{State: Unknown}
	if raw != nil {
		s = *raw
		s.State = observationState(s.State)
	}
	if s.State == Present && s.Version <= 0 {
		s.State = Unknown
	}
	o.assess(t, name, path, s.State, s.Detail)
	return &s
}

func (o *Observation) normalizeCapabilities(t Target) {
	list := o.Capabilities
	o.Capabilities = nil
	expectedList := expectedCapabilities(t)
	if t.Worker == nil && slices.ContainsFunc(list, func(c CapabilityObservation) bool { return c.ID == "architecture" && c.Domain == "" }) {
		expectedList = append(expectedList, CapabilityObservation{ID: "architecture", State: Unknown})
	}
	for _, expected := range expectedList {
		capability := expected
		if index := slices.IndexFunc(list, func(item CapabilityObservation) bool {
			return item.ID == expected.ID && item.Domain == expected.Domain
		}); index >= 0 {
			capability = list[index]
			capability.State = observationState(capability.State)
		}
		subject := capability.ID
		if capability.Domain != "" {
			subject += "/" + capability.Domain
		}
		if capability.State == Missing {
			o.Findings = append(o.Findings, Finding{"capability_missing", SeverityBlocker, t.ID, subject,
				observedDetail("Required capability is unavailable.", capability.Detail)})
		} else {
			o.assess(t, "capability", subject, capability.State, capability.Detail)
		}
		o.Capabilities = append(o.Capabilities, capability)
	}
	if t.Role == Worker {
		switch o.WorkerActivity {
		case "idle", "active":
		default:
			o.WorkerActivity = Unknown
			o.assess(t, "worker_activity", "", Unknown, "")
		}
	} else {
		o.WorkerActivity = ""
	}
}

func (o *Observation) assess(t Target, code, subject, state, detail string) {
	switch state {
	case Unknown:
		o.Findings = append(o.Findings, Finding{code + "_unknown", SeverityUnknown, t.ID, subject,
			observedDetail("This observation is unavailable.", detail)})
	case Mismatch:
		o.Findings = append(o.Findings, Finding{code + "_mismatch", SeverityBlocker, t.ID, subject,
			observedDetail("The observed resource differs from the required state.", detail)})
	}
}

type managedPath struct {
	path, kind, code, digest string
}

func managedPaths(t Target) []managedPath {
	paths := []managedPath{
		{t.Paths.Root, "directory", "managed_root", ""},
		{t.Paths.Config, "configuration", "configuration", t.ConfigDigest},
		{t.Paths.Data, "directory", "data_directory", ""},
		{t.Paths.UnitDir, "directory", "unit_directory", ""},
	}
	if t.Worker != nil && len(t.EnabledRouteDomains()) != 0 {
		paths = append(paths, managedPath{t.Worker.OverlayConfig, "overlay_configuration", "overlay_configuration", ""})
	}
	for _, artifact := range t.Artifacts {
		paths = append(paths, managedPath{artifact.Path, "artifact", "artifact", artifact.Digest})
	}
	return paths
}

func expectedCapabilities(t Target) []CapabilityObservation {
	var ids []string
	if t.Worker != nil {
		ids = append(ids, "architecture", "kvm", "cpu-flags", "clocksource", "kernel-release", "cgroup-v2", "disk")
		if t.Worker.KernelABI != "" {
			ids = append(ids, "kernel-abi")
		}
		if t.Worker.SavedFilesUnit != "" {
			ids = append(ids, "saved-files-mount-namespace", "saved-files-loop", "saved-files-tools")
		}
		if t.Worker.BucketStorage != nil {
			ids = append(ids, "bucket-broker-socket", "bucket-cache", "bucket-block-range")
		}
	}
	capabilities := make([]CapabilityObservation, 0, len(ids))
	for _, id := range ids {
		capabilities = append(capabilities, CapabilityObservation{ID: id, State: Unknown})
	}
	if t.Worker != nil {
		for _, domain := range t.EnabledRouteDomains() {
			for _, id := range []string{"wireguard-config", "wireguard-tool", "wireguard-kernel", "wireguard-namespace"} {
				capabilities = append(capabilities, CapabilityObservation{ID: id, Domain: domain, State: Unknown})
			}
		}
	}
	return capabilities
}

func observationState(state string) string {
	switch state {
	case Present, Missing, Mismatch:
		return state
	default:
		return Unknown
	}
}

func observedDetail(fallback, detail string) string {
	if detail != "" {
		return detail
	}
	return fallback
}

func sortFindings(list []Finding) []Finding {
	result := sorted(list, func(a, b Finding) bool {
		return compareKeys(a.TargetID, a.Code, a.Subject, a.Severity, a.Message) < compareKeys(b.TargetID, b.Code, b.Subject, b.Severity, b.Message)
	})
	if result == nil {
		return []Finding{}
	}
	return slices.Compact(result)
}

func compareKeys(parts ...string) string { return strings.Join(parts, "\x00") }

func digestJSON(v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data)), nil
}

func unitPath(t Target, name string) string { return path.Join(t.Paths.UnitDir, name) }
