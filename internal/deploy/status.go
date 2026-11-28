package deploy

import (
	"context"
	"slices"
)

type Status struct {
	Format          int            `json:"format"`
	ConfigDigest    string         `json:"config_digest"`
	InstallRevision string         `json:"install_revision"`
	Release         *ReleasePin    `json:"release_manifest,omitempty"`
	ClusterLock     ClusterLock    `json:"cluster_lock"`
	Targets         []TargetStatus `json:"targets"`
	Findings        []Finding      `json:"findings"`
	Ready           bool           `json:"ready"`
}

type TargetStatus struct {
	ID       string            `json:"id"`
	Role     Role              `json:"role"`
	Revision string            `json:"observed_install_revision,omitempty"`
	State    string            `json:"state"`
	Units    []UnitObservation `json:"units,omitempty"`
}

// BuildStatus reports the installation and unit state using the same read-only
// evidence and compatibility rules as a deployment plan.
func BuildStatus(ctx context.Context, config Config, selection Selection, observer Observer) (Status, error) {
	plan, err := BuildPlan(ctx, config, selection, observer)
	if err != nil {
		return Status{}, err
	}
	status := Status{Format: plan.Format, ConfigDigest: plan.ConfigDigest, InstallRevision: plan.InstallRevision,
		Release: plan.Release, ClusterLock: plan.ClusterLock, Findings: plan.Findings, Ready: plan.Executable}
	for _, target := range plan.Targets {
		state := "current"
		switch {
		case slices.ContainsFunc(plan.Findings, func(f Finding) bool {
			return (f.TargetID == target.Desired.ID || f.TargetID == "") && f.Severity == SeverityBlocker
		}):
			state = ActionBlocked
		case slices.ContainsFunc(plan.Findings, func(f Finding) bool {
			return (f.TargetID == target.Desired.ID || f.TargetID == "") && f.Severity == SeverityUnknown
		}):
			state = ActionUnknown
		case target.InstallAction == ActionCreate:
			state = "uninstalled"
		case target.InstallAction == ActionUpdate || target.Restart != "none":
			state = "changes_pending"
		case slices.ContainsFunc(target.Units, func(u UnitObservation) bool { return u.Activity != "active" }):
			state = "unit_inactive"
		}
		status.Targets = append(status.Targets, TargetStatus{ID: target.Desired.ID, Role: target.Desired.Role,
			Revision: target.ObservedRevision, State: state, Units: target.Units})
		status.Ready = status.Ready && state == "current"
	}
	return status, nil
}
