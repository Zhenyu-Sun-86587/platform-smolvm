package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/automationdocs"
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

const copyableAutomationJobs = ` FROM automation_jobs WHERE machine_id=? AND
	(state IN ('running','background','retrying','blocked','paused','ready')
	 OR (state='stopped' AND json_extract(body,'$.enabled') IS NOT NULL))`

func (j *Job) hasCopyableAutomations(ctx context.Context) (bool, error) {
	var hasJobs bool
	err := j.DB.ReadDB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1"+copyableAutomationJobs+")", j.Binding.MachineID).Scan(&hasJobs)
	return hasJobs, err
}

func readCopyableAutomationJobs(ctx context.Context, query automationDefinitionQueryer, machine string) ([]automation.JobRecord, error) {
	rows, err := query.QueryContext(ctx, "SELECT body"+copyableAutomationJobs+" ORDER BY id", machine)
	if err != nil {
		return nil, err
	}
	return automation.ReadJobs(rows)
}

func (j *Job) captureAutomationDefinitions(ctx context.Context, query automationDefinitionQueryer, frozen map[string]bool) ([]automation.JobRecord, error) {
	jobs, err := readCopyableAutomationJobs(ctx, query, j.Binding.MachineID)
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

func (j *Job) IsolatedMachine(ctx context.Context, machine string) (bool, error) {
	spec, err := j.DB.GetMachineSpec(ctx, machine)
	return spec.Current.Isolated != nil && *spec.Current.Isolated, err
}

// Save just the definitions and descriptions for copies without a live Job
// barrier, such as a stopped source or a clean task snapshot.
func (j *Job) CapturePausedJobDefinitions(ctx context.Context, machine string) (json.RawMessage, int, error) {
	tx, err := j.DB.ReadDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	jobs, err := readCopyableAutomationJobs(ctx, tx, machine)
	if err != nil {
		return nil, 0, err
	}
	results := make([]capturedSnapshotAutomation, 0, len(jobs))
	for _, job := range jobs {
		description, err := automationdocs.CaptureSnapshotDescription(ctx, tx, job.ID, job.SourceHash)
		if err != nil {
			return nil, 0, err
		}
		// A portable definition needs no execution credentials or device proof.
		job = pausedAutomation(machine, job)
		job.PrincipalID, job.SourceDeviceID, job.SourceBinding = "", "", ""
		results = append(results, capturedSnapshotAutomation{Definition: job, Description: description})
	}
	if len(results) == 0 {
		return nil, 0, nil
	}
	return JSON(results), len(results), tx.Commit()
}

func (j *Job) RestorePausedJobDefinitions(ctx context.Context, tx *sql.Tx, machine string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var jobs []capturedSnapshotAutomation
	if err := json.Unmarshal(raw, &jobs); err != nil {
		return err
	}
	return j.savePausedSnapshotAutomations(ctx, tx, machine, jobs)
}

func (j *Job) savePausedForkAutomations(ctx context.Context, tx *sql.Tx, child string, jobs []automation.JobRecord) error {
	spec, err := j.DB.GetMachineSpecTx(ctx, tx, child)
	if err != nil {
		return err
	}
	isolated := spec.Current.Isolated != nil && *spec.Current.Isolated
	for _, source := range jobs {
		job := j.derivePausedAutomation(child, source, isolated)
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

func (j *Job) derivePausedAutomation(child string, source automation.JobRecord, isolated bool) automation.JobRecord {
	job := pausedAutomation(child, source)
	if isolated || job.PrincipalID != j.Op.PrincipalID {
		job.SourceDeviceID, job.SourceBinding = "", ""
	}
	job.PrincipalID = j.Op.PrincipalID
	return job
}

func pausedAutomation(child string, source automation.JobRecord) automation.JobRecord {
	job := source
	job.ID = automation.JobID(child, job.EntryPath)
	job.MachineID = child
	job.State, job.Generation, job.Attempt = "paused", 1, 0
	job.RunID, job.TaskID, job.Error = "", "", ""
	job.GuestGrantID, job.CredentialID, job.SourceCredentialID = "", "", ""
	if job.Enabled != nil {
		off := false
		job.Enabled = &off
		job.NextScheduledAt = nil
	}
	job.NextAttemptAt, job.LastRunAt, job.EnvRevision = nil, nil, nil
	job.Bindings = append([]automation.Dependency(nil), source.Bindings...)
	for i := range job.Bindings {
		job.Bindings[i].AuthorizationURL, job.Bindings[i].ConnectionID = "", ""
	}
	job.Registrations = append([]automation.Registration(nil), source.Registrations...)
	for i := range job.Registrations {
		job.Registrations[i].ProviderID = ""
		job.Registrations[i].NextAt = nil
	}
	return job
}
