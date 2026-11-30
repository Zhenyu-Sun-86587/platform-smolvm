package deploy

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
)

const (
	ActionCreate    = "create"
	ActionUpdate    = "update"
	ActionUnchanged = "unchanged"
	ActionUnknown   = "unknown"
	ActionBlocked   = "blocked"
)

type Plan struct {
	Format          int          `json:"format"`
	Digest          string       `json:"plan_digest,omitempty"`
	ConfigDigest    string       `json:"config_digest"`
	EvidenceDigest  string       `json:"evidence_digest"`
	InstallRevision string       `json:"install_revision"`
	Release         *ReleasePin  `json:"release_manifest,omitempty"`
	Executable      bool         `json:"executable"`
	ClusterLock     ClusterLock  `json:"cluster_lock"`
	Targets         []TargetPlan `json:"targets"`
	Findings        []Finding    `json:"findings"`
}

type TargetPlan struct {
	Desired          Target            `json:"desired"`
	ObservedRevision string            `json:"observed_install_revision,omitempty"`
	InstallAction    string            `json:"install_action"`
	Changes          []Change          `json:"changes"`
	PlatformSchema   *SchemaChange     `json:"platform_schema,omitempty"`
	WorkerSchema     *SchemaChange     `json:"worker_schema,omitempty"`
	RetainReaders    []ReaderRetention `json:"retain_readers"`
	Restart          string            `json:"restart"`
	WorkerMigration  string            `json:"worker_migration,omitempty"`
	Units            []UnitObservation `json:"observed_units,omitempty"`
}

type Change struct {
	Kind           string `json:"kind"`
	Path           string `json:"path"`
	Action         string `json:"action"`
	ObservedDigest string `json:"observed_digest,omitempty"`
	DesiredDigest  string `json:"desired_digest,omitempty"`
}

type SchemaChange struct {
	Path           string `json:"path"`
	Observed       int    `json:"observed,omitempty"`
	Desired        int    `json:"desired"`
	Action         string `json:"action"`
	BackupRequired bool   `json:"backup_required"`
}

type ReaderRetention struct {
	ReaderReference
	State          string `json:"state"`
	ReaderTargetID string `json:"reader_target_id,omitempty"`
	ReaderPath     string `json:"reader_path,omitempty"`
}

func BuildPlan(ctx context.Context, config Config, selection Selection, observer Observer) (Plan, error) {
	config, err := normalizeConfig(config)
	if err != nil {
		return Plan{}, InputError{err.Error()}
	}
	var release *ReleaseManifest
	var releaseErr error
	if config.Release != nil {
		verified, err := verifyRelease(ctx, config.Release.Path, config.Release.Digest)
		releaseErr = err
		if err == nil {
			release = &verified
		}
		if ctx.Err() != nil {
			return Plan{}, ctx.Err()
		}
	}
	inventory, err := buildInventory(ctx, config, selection, observer)
	if err != nil {
		return Plan{}, err
	}
	for i := range inventory.Targets {
		inventory.Targets[i].Observed.Recorded = nil
		// Broker readiness can change while the reviewed installation plan is applied.
		inventory.Targets[i].Observed.WorkerBroker = ""
	}
	evidenceDigest, err := digestJSON(inventory)
	if err != nil {
		return Plan{}, err
	}
	result := Plan{Format: Format, ConfigDigest: inventory.ConfigDigest, EvidenceDigest: evidenceDigest,
		InstallRevision: config.InstallRevision, Release: config.Release, ClusterLock: inventory.ClusterLock, Findings: inventory.Findings}
	if releaseErr != nil {
		result.Findings = append(result.Findings, Finding{"release_verification_failed", SeverityBlocker, "", config.Release.Path, releaseErr.Error()})
	}
	for _, item := range inventory.Targets {
		t, findings := planTarget(config, inventory.Targets, inventory.RestrictedBundles, item, release)
		result.Targets = append(result.Targets, t)
		result.Findings = append(result.Findings, findings...)
	}
	result.Findings = sortFindings(result.Findings)
	result.Executable = !slices.ContainsFunc(result.Findings, func(f Finding) bool { return f.Severity == SeverityBlocker || f.Severity == SeverityUnknown })
	result.Digest, err = digestJSON(result)
	return result, err
}

// ValidatePlanDigest verifies the canonical reviewed plan with its digest field omitted.
func ValidatePlanDigest(plan Plan) error {
	expected := plan.Digest
	plan.Digest = ""
	actual, err := digestJSON(plan)
	if err != nil {
		return err
	}
	if !digestPattern.MatchString(expected) || actual != expected {
		return errors.New("deployment plan digest differs")
	}
	return nil
}

// ConfigDigest identifies normalized deployment configuration.
func ConfigDigest(config Config) (string, error) {
	normalized, err := normalizeConfig(config)
	if err != nil {
		return "", InputError{err.Error()}
	}
	return digestJSON(normalized)
}

func planTarget(config Config, targets []InventoryTarget, restrictedBundles []string, item InventoryTarget, release *ReleaseManifest) (TargetPlan, []Finding) {
	t, o := item.Desired, item.Observed
	plan := TargetPlan{Desired: t, ObservedRevision: o.Install.Revision, RetainReaders: []ReaderRetention{}, Restart: "none"}
	var findings []Finding
	if o.Lock.Held {
		plan.InstallAction = ActionBlocked
	} else {
		plan.InstallAction = fileAction(o.Install.State, o.Install.Revision, config.InstallRevision)
	}
	if release != nil && plan.InstallAction == ActionUnchanged && !installedReleaseMatches(o.Install, t, release.Version, config.Release.Digest) {
		plan.InstallAction = ActionBlocked
		findings = append(findings, Finding{"install_revision_reused", SeverityBlocker, t.ID, t.Paths.InstallState,
			"Select a new install_revision when the release, role configuration or RuntimeBundle changes."})
	}
	if release != nil {
		plan.Units = o.Units
	}
	for i, spec := range managedPaths(t) {
		p := o.Paths[i]
		change := makeChange(p, spec.digest)
		if p.State == Present && o.Install.State == Missing && change.Action == ActionUpdate {
			change.Action = ActionBlocked
			findings = append(findings, unmanagedFile(t, change.Path))
		}
		stagedArtifact := false
		if spec.kind == "artifact" && release != nil {
			artifact := slices.IndexFunc(t.Artifacts, func(a Artifact) bool { return a.Path == p.Path })
			_, stagedArtifact = release.ArtifactPath(t, t.Artifacts[artifact])
		}
		if spec.kind == "artifact" && !stagedArtifact && (change.Action == ActionCreate || change.Action == ActionUpdate || release != nil) {
			change.Action = ActionBlocked
			findings = append(findings, Finding{"pinned_artifact_unavailable", SeverityBlocker, t.ID, p.Path,
				"Stage the release artifact matching the configured digest before proceeding."})
		}
		if spec.kind == "configuration" && config.Release != nil && change.Action != ActionUnchanged {
			change.Action = ActionBlocked
			findings = append(findings, Finding{"role_configuration_not_staged", SeverityBlocker, t.ID, p.Path,
				"Stage role configuration on the target with the exact configured digest before reviewing an installation."})
		}
		plan.Changes = append(plan.Changes, change)
		if spec.kind == "overlay_configuration" && p.State == Missing {
			findings = append(findings, Finding{"overlay_configuration_missing", SeverityBlocker, t.ID, p.Path,
				"Stage the configured private-network overlay file and verify its namespace before proceeding."})
		}
	}
	for i, u := range o.Units {
		digest := t.Units[i].Digest
		unitPath := unitPath(t, u.Name)
		if release != nil {
			pinned := release.unitDigest(t, u.Name)
			if pinned == "" || (digest != "" && digest != pinned) {
				findings = append(findings, Finding{"release_unit_mismatch", SeverityBlocker, t.ID, unitPath,
					"The configured systemd unit and digest must match a role unit supplied in the pinned release."})
			}
			digest = pinned
		}
		action := fileAction(u.State, u.Digest, digest)
		if o.Install.State == Missing && (u.Activity == "active" || u.Activity == "transitioning" ||
			(u.State == Present && (digest == "" || action == ActionUpdate))) {
			action = ActionBlocked
			findings = append(findings, unmanagedFile(t, unitPath))
		}
		plan.Changes = append(plan.Changes, Change{"systemd_unit", unitPath, action, u.Digest, digest})
	}
	if t.Bundle != nil {
		b := o.Bundle
		action := fileAction(b.State, b.Digest, t.Bundle.Digest)
		if b.State == Present && o.Install.State == Present && o.Install.BundleDigest != "" &&
			(o.Install.BundleDigest != t.Bundle.Digest || o.Install.ReaderID != t.Bundle.ReaderID) {
			action = ActionUpdate
		}
		stagedBundle := release != nil && matchesReleaseBundle(t, release.RuntimeBundle)
		if b.State == Missing && !stagedBundle {
			action = ActionBlocked
			findings = append(findings, Finding{"pinned_runtime_bundle_unavailable", SeverityBlocker, t.ID, b.Path,
				"Stage and verify the configured RuntimeBundle and exact reader before proceeding."})
		}
		if slices.Contains(restrictedBundles, t.Bundle.Digest) {
			action = ActionBlocked
			findings = append(findings, Finding{"runtime_bundle_restricted", SeverityBlocker, t.ID, b.Path,
				"Review the Bundle's registered security policy before selecting it."})
		}
		plan.Changes = append(plan.Changes, Change{"runtime_bundle", b.Path, action, b.Digest, t.Bundle.Digest})
	}
	if t.Role == Control {
		plan.PlatformSchema, findings = planSchema(t, o.PlatformSchema, t.Paths.PlatformDB, config.PlatformSchema, o.Install.State, "platform_schema", findings)
	}
	if t.Role == Worker {
		plan.WorkerSchema, findings = planSchema(t, o.WorkerSchema, t.Paths.WorkerDB, config.WorkerSchema, o.Install.State, "worker_schema", findings)
		if (t.Worker.SavedFilesUnit != "" || t.Worker.BucketStorage != nil) && config.WorkerSchema < 35 {
			findings = append(findings, Finding{"worker_feature_schema", SeverityBlocker, t.ID, t.Paths.WorkerDB,
				"Selected saved-file and Bucket features require Worker schema 35 or later."})
		}
	}
	if release != nil {
		findings = append(findings, checkReleaseTarget(config, release, t)...)
	}
	for _, ref := range o.ReaderReferences {
		retention := retainReader(targets, restrictedBundles, t, ref)
		plan.RetainReaders = append(plan.RetainReaders, retention)
		if retention.State != "retain" {
			findings = append(findings, Finding{"referenced_reader_" + retention.State, SeverityBlocker, t.ID, ref.Kind + "/" + ref.ID,
				"Establish that the original RuntimeBundle and exact reader remain installed and allowed for this reference."})
		}
	}
	changed := plan.InstallAction == ActionCreate || plan.InstallAction == ActionUpdate || changedSchema(plan.PlatformSchema) || changedSchema(plan.WorkerSchema) ||
		slices.ContainsFunc(plan.Changes, func(c Change) bool { return c.Action == ActionCreate || c.Action == ActionUpdate })
	if changed {
		switch o.Install.State {
		case Present:
			plan.Restart = "required"
		case Missing:
			plan.Restart = "start_units"
		case Unknown:
			plan.Restart = Unknown
		}
	}
	if plan.Restart == "required" || plan.Restart == "start_units" {
		for _, unit := range o.Units {
			if strings.Contains(unit.Name, "@.") || unit.Activity == "active" || unit.Activity == "inactive" {
				continue
			}
			severity := SeverityUnknown
			if unit.Activity == "transitioning" {
				severity = SeverityBlocker
			}
			findings = append(findings, Finding{"systemd_activity_" + unitActivity(unit.Activity), severity, t.ID, unit.Name,
				"Establish a stable systemd unit state before changing the installation."})
		}
	}
	if t.Role == Worker {
		plan.WorkerMigration = "none"
		switch {
		case plan.Restart == "required" && o.WorkerActivity == "active":
			plan.WorkerMigration = "drain_or_downtime_required"
			findings = append(findings, Finding{"worker_drain_or_downtime_required", SeverityBlocker, t.ID, "",
				"Drain active Worker workloads through an available migration path or arrange a downtime window before restarting."})
		case o.WorkerActivity == Unknown:
			plan.WorkerMigration = Unknown
		}
	}
	return plan, findings
}

func (m ReleaseManifest) unitDigest(target Target, unit string) string {
	source := ReleaseUnitPath(unit)
	if !slices.Contains(m.Roles[target.Role], source) {
		return ""
	}
	for _, file := range m.Files {
		if file.Path == source {
			return "sha256:" + file.SHA256
		}
	}
	return ""
}

func matchesReleaseBundle(target Target, bundle ReleaseBundle) bool {
	return target.Bundle != nil && target.Paths.BundleHistory != "" && target.Bundle.Digest == bundle.Digest &&
		target.Bundle.ReaderID == bundle.ReaderID && target.Bundle.Manifest ==
		path.Join(target.Paths.BundleHistory, strings.TrimPrefix(bundle.Digest, "sha256:"), path.Base(bundle.Manifest))
}

func checkReleaseTarget(config Config, release *ReleaseManifest, t Target) []Finding {
	var findings []Finding
	add := func(code, subject, message string) {
		findings = append(findings, Finding{code, SeverityBlocker, t.ID, subject, message})
	}
	if t.Role == Control && config.PlatformSchema != release.PlatformSchema ||
		t.Role == Worker && config.WorkerSchema != release.WorkerSchema {
		add("release_schema_mismatch", "", "Configure the exact schema version supported by the pinned release for this role.")
	}
	if t.Role == Worker && !matchesReleaseBundle(t, release.RuntimeBundle) {
		add("release_runtime_bundle_mismatch", t.Bundle.Manifest, "Configure the release RuntimeBundle, exact reader and digest-addressed history path.")
	}
	if t.Role != Worker && t.Bundle != nil {
		add("release_runtime_bundle_role", t.Bundle.Manifest, "The pinned release installs RuntimeBundles on the Worker role.")
	}
	for _, template := range releaseRoleUnits[t.Role] {
		required := roleUnitName(template, t.Paths.Root)
		if !slices.ContainsFunc(t.Units, func(u ManagedUnit) bool { return u.Name == required }) {
			add("release_unit_instance_required", required, "Configure the managed role unit instance for this target root.")
		}
	}
	if t.Role == Worker {
		hasSlice := slices.Contains(release.Roles[Worker], ReleaseUnitPath(workerVMSlice))
		if hasSlice && !slices.Contains(t.UnitNames(), workerVMSlice) {
			add("release_unit_instance_required", workerVMSlice, "Configure the managed VM slice from the pinned release.")
		}
		if !hasSlice && t.Worker.Admission != nil {
			add("worker_admission_not_supported", workerVMSlice, "Worker admission settings require a pinned release with the managed VM slice.")
		}
	}
	for _, unit := range t.Units {
		template := path.Base(ReleaseUnitPath(unit.Name))
		if strings.Contains(template, "@") && unit.Name != roleUnitName(template, t.Paths.Root) {
			add("release_unit_instance_mismatch", unit.Name, "The unit instance must identify the managed role environment under this target root.")
		}
	}
	return findings
}

func unmanagedFile(t Target, subject string) Finding {
	return Finding{"unmanaged_file_present", SeverityBlocker, t.ID, subject,
		"Establish ownership of the existing managed path or unit before changing the installation."}
}

func unitActivity(activity string) string {
	if activity == "transitioning" {
		return activity
	}
	return Unknown
}

func makeChange(p PathObservation, desired string) Change {
	return Change{p.Kind, p.Path, fileAction(p.State, p.Digest, desired), p.Digest, desired}
}

func fileAction(state, observed, desired string) string {
	switch state {
	case Unknown:
		return ActionUnknown
	case Missing:
		return ActionCreate
	case Mismatch:
		return ActionBlocked
	case Present:
		if desired != "" && desired != observed {
			return ActionUpdate
		}
		return ActionUnchanged
	default:
		return ActionUnknown
	}
}

func changedSchema(schema *SchemaChange) bool {
	return schema != nil && (schema.Action == "initialize" || schema.Action == "migrate")
}

func planSchema(t Target, s *SchemaObservation, path string, desired int, install, code string, findings []Finding) (*SchemaChange, []Finding) {
	schema := &SchemaChange{Path: path, Observed: s.Version, Desired: desired, Action: fileAction(s.State, "", "")}
	switch {
	case s.State == Missing && install == Present:
		schema.Action = ActionBlocked
		findings = append(findings, Finding{code + "_missing", SeverityBlocker, t.ID, path,
			"Restore or identify the missing database for the existing installation."})
	case s.State == Missing:
		schema.Action = "initialize"
	case s.State == Present && install == Missing:
		schema.Action = ActionBlocked
		findings = append(findings, Finding{code + "_unmanaged", SeverityBlocker, t.ID, path,
			"An existing database has no installation marker. Establish its ownership before planning a managed install."})
	case s.State == Present && s.Version > desired:
		schema.Action = ActionBlocked
		findings = append(findings, Finding{code + "_downgrade", SeverityBlocker, t.ID, path,
			"The database schema exceeds the desired release schema. A binary downgrade cannot reverse it."})
	case s.State == Present && s.Version < desired:
		schema.Action = "migrate"
		schema.BackupRequired = true
	}
	return schema, findings
}

func retainReader(targets []InventoryTarget, restrictedBundles []string, owner Target, ref ReaderReference) ReaderRetention {
	result := ReaderRetention{ReaderReference: ref, State: "missing"}
	if ref.ReaderID == "" || ref.BundleDigest == "" {
		result.State = "unknown"
		return result
	}
	if slices.Contains(restrictedBundles, ref.BundleDigest) {
		result.State = "restricted"
		return result
	}
	for _, target := range targets {
		if (ref.TargetID != "" && target.Desired.ID != ref.TargetID) ||
			(ref.TargetID == "" && owner.Role == Worker && target.Desired.ID != owner.ID) {
			continue
		}
		readers := target.Observed.Readers
		if target.Observed.Bundle.State == Present &&
			!slices.ContainsFunc(readers, func(r ReaderObservation) bool { return r.Digest == target.Observed.Bundle.Digest }) {
			readers = append(slices.Clone(readers), ReaderObservation{BundleObservation: target.Observed.Bundle})
		}
		for _, reader := range readers {
			if reader.Digest != ref.BundleDigest {
				continue
			}
			switch {
			case reader.State == Present && reader.ReaderID == ref.ReaderID && validPath(reader.Path):
				result.State, result.ReaderTargetID, result.ReaderPath = "retain", target.Desired.ID, reader.Path
				return result
			case reader.State == Mismatch || (reader.State == Present && reader.ReaderID != ref.ReaderID):
				result.State = "mismatch"
			case reader.State == Unknown || (reader.State == Present && !validPath(reader.Path)):
				if result.State == "missing" {
					result.State = "unknown"
				}
			}
		}
		if result.State == "missing" && target.Observed.ReaderHistory == Unknown {
			result.State = "unknown"
		}
	}
	return result
}
