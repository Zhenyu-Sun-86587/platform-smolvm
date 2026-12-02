package lifecycle

import (
	"context"
	"database/sql"
	"errors"

	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/tasks"
)

func (j *Job) verifyFrozenAutomation(ctx context.Context, frozen tasks.FrozenTask) error {
	run, err := automation.GetRun(ctx, j.DB.ReadDB(), frozen.ManagedPayload.AutomationRunID)
	if errors.Is(err, registry.ErrNotFound) || (err == nil && (run.MachineID != j.Binding.MachineID || run.TaskID != frozen.ID ||
		run.BindingID != j.Binding.ID || run.BindingGeneration != j.Binding.Generation || run.ProofHash == "")) {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "frozen Automation process does not match its accepted Task"}
	}
	return err
}

type automationDefinitionQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (j *Job) captureAutomationDefinitions(ctx context.Context, query automationDefinitionQueryer, frozen map[string]bool) ([]automation.JobRecord, error) {
	rows, err := query.QueryContext(ctx, `SELECT body FROM automation_jobs
        WHERE machine_id=? AND (state IN ('running','background','retrying','blocked','paused') OR json_extract(body,'$.enabled') IS NOT NULL) ORDER BY id`, j.Binding.MachineID)
	if err != nil {
		return nil, err
	}
	jobs, err := automation.ReadJobs(rows)
	if err != nil {
		return nil, err
	}
	for _, job := range jobs {
		if job.State == "background" && !frozen[job.RunID] {
			return nil, &Failure{"CAPABILITY_NOT_VERIFIED", "a background Automation was not captured while frozen"}
		}
	}
	return jobs, nil
}

func (j *Job) savePausedForkAutomations(ctx context.Context, tx *sql.Tx, child string, jobs []automation.JobRecord) error {
	for _, source := range jobs {
		job := pausedAutomation(child, source)
		if err := automation.SaveJob(ctx, tx, job); err != nil {
			return err
		}
		if j.CopyAutomationDescription != nil {
			if err := j.CopyAutomationDescription(ctx, tx, source.ID, job.ID, source.SourceHash); err != nil {
				return err
			}
		}
	}
	return nil
}

func pausedAutomation(child string, source automation.JobRecord) automation.JobRecord {
	job := source
	job.ID = automation.JobID(child, job.EntryPath)
	job.MachineID = child
	job.State, job.Generation, job.Attempt = "paused", 1, 0
	job.RunID, job.TaskID, job.Error = "", "", ""
	if job.Enabled != nil {
		off := false
		job.Enabled = &off
		job.NextScheduledAt = nil
	}
	job.NextAttemptAt, job.LastRunAt, job.EnvRevision = nil, nil, nil
	job.Bindings = append([]automation.Dependency(nil), source.Bindings...)
	for i := range job.Bindings {
		job.Bindings[i].AuthorizationURL = ""
	}
	job.Registrations = append([]automation.Registration(nil), source.Registrations...)
	for i := range job.Registrations {
		job.Registrations[i].ProviderID = ""
		job.Registrations[i].NextAt = nil
	}
	return job
}
