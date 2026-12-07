package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode"

	systemdebian "sandbox-platform/guest/templates/system-debian"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/machinespec"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

const (
	automationWorkspace  = systemdebian.WorkspaceHome + "/workspace"
	automationManagedDir = automationWorkspace + "/.automations"
)

type automationDefinitionInput struct {
	MachineID     string `json:"machine_id"`
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	Schedule      string `json:"schedule,omitempty"`
	Command       string `json:"command,omitempty"`
	ScriptPath    string `json:"script_path,omitempty"`
	ScriptContent string `json:"script_content,omitempty"`
	Enabled       *bool  `json:"enabled,omitempty"`
	Overwrite     bool   `json:"overwrite,omitempty"`
}

func automationDeadline(schedule string, now time.Time) (*time.Time, error) {
	if schedule == "manual" {
		return nil, nil
	}
	due, err := machinespec.NextCron(schedule, now)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid UTC cron schedule", registry.ErrInvalid)
	}
	return &due, nil
}

func (s *Server) createAutomation(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var in automationDefinitionInput
	if err := decode(r, &in); err != nil {
		return err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.MachineID == "" || in.Name == "" || len(in.Name) > 128 || strings.ContainsAny(in.Name, "/\\") || strings.IndexFunc(in.Name, unicode.IsControl) >= 0 || len(in.Description) > 4096 {
		return registry.ErrInvalid
	}
	if in.Schedule == "" {
		in.Schedule = "manual"
	}
	next, err := automationDeadline(in.Schedule, s.automation.now())
	if err != nil {
		return err
	}
	enabled := in.Enabled == nil || *in.Enabled
	if !enabled {
		next = nil
	}
	managedShellPath := false
	if in.ScriptPath == "" {
		in.ScriptPath = path.Join(automationManagedDir, in.Name+".run.ts")
		managedShellPath = true
	}
	if path.Clean(in.ScriptPath) != in.ScriptPath || !strings.HasPrefix(in.ScriptPath, automationWorkspace+"/") || !strings.HasSuffix(in.ScriptPath, ".run.ts") || len(in.ScriptPath) > 4096 || strings.IndexFunc(in.ScriptPath, unicode.IsControl) >= 0 {
		return registry.ErrInvalid
	}
	source := in.ScriptContent
	if strings.TrimSpace(source) == "" {
		if strings.TrimSpace(in.Command) == "" {
			return fmt.Errorf("%w: command or script_content is required", registry.ErrInvalid)
		}
		command, _ := json.Marshal(in.Command)
		source = "import { execFileSync } from 'node:child_process'\nexecFileSync('/bin/sh', ['-c', " + string(command) + "], { stdio: 'inherit' })\n"
	}
	if len(source) > rt.PrivateGuestUploadLimit {
		return fmt.Errorf("%w: staged source exceeds %d bytes", registry.ErrInvalid, rt.PrivateGuestUploadLimit)
	}
	var created automation.JobRecord
	raw, err := s.applyMutation(r, p, in, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		var machine string
		// Names are unique. Prefer an exact ID if a name also matches.
		err := tx.QueryRowContext(ctx, `SELECT id FROM machines WHERE deleted_at IS NULL AND (id=? OR name=?) AND (?='' OR id=?) ORDER BY (id=?) DESC LIMIT 1`, in.MachineID, in.MachineID, p.Scope.MachineID, p.Scope.MachineID, in.MachineID).Scan(&machine)
		if errors.Is(err, sql.ErrNoRows) {
			return registry.MutationResult{}, registry.ErrNotFound
		}
		if err != nil {
			return registry.MutationResult{}, err
		}
		if err := p.Authorize(auth.ActionManage, machine); err != nil {
			return registry.MutationResult{}, err
		}
		id := automation.JobID(machine, in.ScriptPath)
		if _, err := automation.GetJob(ctx, tx, id); err == nil {
			return registry.MutationResult{}, registry.ErrConflict
		} else if !errors.Is(err, registry.ErrNotFound) {
			return registry.MutationResult{}, err
		}
		bridge := principalBridgeSource(p)
		created = automation.JobRecord{
			Job: automation.Job{
				ID: id, MachineID: machine, EntryPath: in.ScriptPath, Name: in.Name, State: "ready",
				SourceDeviceID: bridge.DeviceID, SourceBinding: bridgeSourceBinding(bridge),
				Definition: automation.Definition{Description: in.Description, Schedule: in.Schedule, Enabled: &enabled, NextScheduledAt: next},
				Bindings:   []automation.Dependency{}, Registrations: []automation.Registration{},
			},
			PrincipalID: p.ID, CredentialID: p.CredentialID, SourceCredentialID: bridge.CredentialID, ScriptContent: source,
		}
		return registry.MutationResult{Response: lifecycle.JSON(created.Job)}, automation.SaveJob(ctx, tx, created)
	})
	if err != nil {
		return err
	}
	s.DB.Notify("events")
	var receipt automation.Job
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return err
	}
	if err := p.Authorize(auth.ActionManage, receipt.MachineID); err != nil {
		return err
	}
	// The definition is durable before the optional guest write. Dispatch stages it
	// again, including when the machine was stopped during creation.
	if created.ID != "" {
		m, err := s.DB.GetMachine(r.Context(), created.MachineID)
		if err == nil && m.CurrentBinding != nil && m.CurrentBinding.PowerState == registry.PowerRunning {
			_ = s.stageAutomationScript(r.Context(), *m.CurrentBinding, created, managedShellPath || in.Overwrite)
		}
	}
	w.Header().Set("Location", "/v1/automations/"+receipt.ID)
	return write(w, http.StatusCreated, raw)
}

func (s *Server) toggleAutomation(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Enabled == nil {
		return registry.ErrInvalid
	}
	if !*in.Enabled {
		return s.stopAutomation(w, r, p, false)
	}
	raw, err := s.applyMutation(r, p, in, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		job, err := automation.GetJob(ctx, tx, r.PathValue("job"))
		if err != nil {
			return registry.MutationResult{}, err
		}
		if job.PrincipalID != p.ID {
			return registry.MutationResult{}, registry.ErrNotFound
		}
		if err := p.Authorize(auth.ActionManage, job.MachineID); err != nil {
			return registry.MutationResult{}, err
		}
		if job.Enabled == nil {
			return registry.MutationResult{}, registry.ErrInvalid
		}
		if !*job.Enabled || job.State == "auth_expired" {
			job.Enabled = in.Enabled
			job.CredentialID = p.CredentialID
			if job.State == "paused" || job.State == "auth_expired" {
				job.State = "ready"
				job.Error = ""
			}
			job.NextScheduledAt, err = automationDeadline(job.Schedule, s.automation.now())
			if err != nil {
				return registry.MutationResult{}, err
			}
		}
		return registry.MutationResult{Response: lifecycle.JSON(job.Job)}, automation.SaveJob(ctx, tx, job)
	})
	if err != nil {
		return err
	}
	s.DB.Notify("events")
	var job automation.Job
	if err := json.Unmarshal(raw, &job); err != nil {
		return err
	}
	if err := p.Authorize(auth.ActionManage, job.MachineID); err != nil {
		return err
	}
	return write(w, http.StatusOK, raw)
}

func (s *Server) stageAutomationScript(ctx context.Context, b registry.Binding, job automation.JobRecord, allowOverwrite bool) error {
	adapter, err := s.ForBinding(b)
	if err != nil {
		return err
	}
	guest, ok := adapter.(rt.NativeGuestControl)
	if !ok {
		return rt.ErrUnsupported
	}
	// Work as the workspace owner. Install the complete file by rename, so the
	// runner never sees a partial script after a timeout or concurrent staging.
	// When allowOverwrite is false, refuse to clobber an existing user file.
	const install = `import os, pathlib, sys, tempfile
dest = pathlib.Path(sys.argv[1])
root = pathlib.Path(sys.argv[2]).resolve()
overwrite = sys.argv[3] == "1"
dest.parent.resolve().relative_to(root)
dest.parent.mkdir(parents=True, exist_ok=True)
if not overwrite and dest.exists():
    sys.exit(0)
with tempfile.NamedTemporaryFile(dir=dest.parent, delete=False) as f:
    try:
        f.write(sys.stdin.buffer.read())
        f.flush()
        if overwrite:
            os.replace(f.name, dest)
        else:
            try:
                os.link(f.name, dest)
            except FileExistsError:
                pass
    finally:
        pathlib.Path(f.name).unlink(missing_ok=True)
`
	overwriteFlag := "0"
	if allowOverwrite {
		overwriteFlag = "1"
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	reply, err := guest.GuestExec(ctx, b.ExecutionRef(), rt.ExecRequest{Command: []string{"/usr/sbin/runuser", "-u", systemdebian.WorkspaceUser, "--", "/usr/bin/python3", "-c", install, job.EntryPath, automationWorkspace, overwriteFlag}, Stdin: job.ScriptContent, TimeoutSeconds: 15})
	if err != nil {
		return err
	}
	if reply.ExitCode != 0 {
		return fmt.Errorf("stage automation script: guest exited %d: %s", reply.ExitCode, reply.Stderr)
	}
	return nil
}
