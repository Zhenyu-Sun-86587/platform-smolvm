package deploy

import (
	"context"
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
	inventory, err := buildInventory(ctx, config, selection, observer)
	if err != nil {
		return Plan{}, err
	}
	for i := range inventory.Targets {
		inventory.Targets[i].Observed.Recorded = nil
	}
	evidenceDigest, err := digestJSON(inventory)
	if err != nil {
		return Plan{}, err
	}
	result := Plan{Format: Format, ConfigDigest: inventory.ConfigDigest, EvidenceDigest: evidenceDigest,
		InstallRevision: config.InstallRevision, ClusterLock: inventory.ClusterLock, Findings: inventory.Findings}
	for _, item := range inventory.Targets {
		t, findings := planTarget(config, inventory.Targets, inventory.RestrictedBundles, item)
		result.Targets = append(result.Targets, t)
		result.Findings = append(result.Findings, findings...)
	}
	result.Findings = sortFindings(result.Findings)
	result.Executable = !slices.ContainsFunc(result.Findings, func(f Finding) bool { return f.Severity == SeverityBlocker || f.Severity == SeverityUnknown })
	result.Digest, err = digestJSON(result)
	return result, err
}

func planTarget(config Config, targets []InventoryTarget, restrictedBundles []string, item InventoryTarget) (TargetPlan, []Finding) {
	t, o := item.Desired, item.Observed
	plan := TargetPlan{Desired: t, ObservedRevision: o.Install.Revision, RetainReaders: []ReaderRetention{}, Restart: "none"}
	var findings []Finding
	if o.Lock.Held {
		plan.InstallAction = ActionBlocked
	} else {
		plan.InstallAction = fileAction(o.Install.State, o.Install.Revision, config.InstallRevision)
	}
	for i, spec := range managedPaths(t) {
		p := o.Paths[i]
		change := makeChange(p, spec.digest)
		if p.State == Present && o.Install.State == Missing && change.Action == ActionUpdate {
			change.Action = ActionBlocked
			findings = append(findings, unmanagedFile(t, change.Path))
		}
		if spec.kind == "artifact" && (change.Action == ActionCreate || change.Action == ActionUpdate) {
			change.Action = ActionBlocked
			findings = append(findings, Finding{"pinned_artifact_unavailable", SeverityBlocker, t.ID, p.Path,
				"Stage the release artifact matching the configured digest before proceeding."})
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
		if b.State == Missing {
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
		if t.Worker.BucketStorage != nil {
			findings = append(findings, Finding{"bucket_storage_production_unverified", SeverityBlocker, t.ID, "",
				"Production Bucket broker lifecycle, conversion and remote commit remain to be verified for this release."})
		}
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
