package platformapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/tasks"
)

var (
	automationHash    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	automationToolkit = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	automationAlias   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
)

func (s *Server) guestAutomationRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	if s.automation == nil {
		return
	}
	s.guestAutomationLaunchRoutes(mux, peer, verify)
	s.guestToolRoutes(mux, peer, verify)
	mux.HandleFunc("POST /v1/guest/automation/{run}/{method}", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		run, err := s.authorizeAutomationGuest(r.Context(), peer, r.PathValue("run"), secret)
		if err != nil {
			return err
		}
		err = s.callGuestAutomation(w, r, peer, run, func(ctx context.Context) error {
			if _, err := verify(r.WithContext(ctx)); err != nil {
				return err
			}
			_, err := s.currentAutomationGuest(ctx, peer, run)
			return err
		})
		return composioError(err)
	}))
}

func (s *Server) authorizeAutomationGuest(ctx context.Context, peer auth.AttestedGuestContext, id, secret string) (automation.RunRecord, error) {
	run, err := automation.GetRun(ctx, s.DB.ReadDB(), id)
	if err != nil || secret == "" || subtle.ConstantTimeCompare([]byte(run.ProofHash), []byte(automation.HashProof(secret))) != 1 {
		return automation.RunRecord{}, auth.ErrUnauthenticated
	}
	return s.currentAutomationGuest(ctx, peer, run)
}

func (s *Server) currentAutomationGuest(ctx context.Context, peer auth.AttestedGuestContext, run automation.RunRecord) (automation.RunRecord, error) {
	if run.MachineID != peer.MachineID || run.BindingID != peer.BindingID || run.BindingGeneration != peer.Generation {
		return automation.RunRecord{}, auth.ErrUnauthenticated
	}
	control, err := s.DB.Control(ctx)
	if err != nil {
		return run, err
	}
	if control.Maintenance || control.ControlEpoch != run.ControlEpoch {
		return run, auth.ErrForbidden
	}
	if _, err := s.automationActor(ctx, run.PrincipalID, run.CredentialID, run.GuestGrantID, run.MachineID); err != nil {
		return run, err
	}
	if err := currentAutomationRun(ctx, s.DB.ReadDB(), run); err != nil {
		return run, err
	}
	if run.ExecutionEpoch == peer.ExecutionEpoch && run.IncarnationID == peer.IncarnationID {
		return run, nil
	}

	// Hibernation changes the execution reference. Accept the inherited proof
	// only after the current Task Manager verifies the same, non-alias Task.
	m, err := s.DB.GetMachine(ctx, run.MachineID)
	if err != nil {
		return run, err
	}
	if m.CurrentBinding == nil || peer.ExecutionEpoch <= run.ExecutionEpoch ||
		m.CurrentBinding.ExecutionEpoch != peer.ExecutionEpoch || m.CurrentBinding.IncarnationID != peer.IncarnationID {
		return run, auth.ErrUnauthenticated
	}
	if task, err := s.automationTask(ctx, *m.CurrentBinding, run); err != nil || task.Terminal() || task.OriginTaskID != "" {
		return run, auth.ErrUnauthenticated
	}
	err = s.updateAutomationRun(ctx, run, func(tx *sql.Tx, row *automation.RunRecord) error {
		row.ExecutionEpoch, row.IncarnationID = peer.ExecutionEpoch, peer.IncarnationID
		run = *row
		return nil
	})
	return run, err
}

func currentAutomationRun(ctx context.Context, q automation.Queryer, run automation.RunRecord) error {
	if run.State != "running" && run.State != "background" {
		return registry.ErrGeneration
	}
	job, err := automation.GetJob(ctx, q, run.JobKey)
	if err == nil {
		if job.Generation != run.Generation || job.RunID != run.ID || (job.State != "running" && job.State != "background") {
			return registry.ErrGeneration
		}
	} else if !errors.Is(err, registry.ErrNotFound) {
		return err
	} else if run.JobID != "" {
		return registry.ErrGeneration
	}
	var latest int64
	if err := q.QueryRowContext(ctx, "SELECT MAX(generation) FROM automation_runs WHERE job_key=?", run.JobKey).Scan(&latest); err != nil {
		return err
	}
	if latest != run.Generation {
		return registry.ErrGeneration
	}
	return nil
}

func (s *Server) updateAutomationRun(ctx context.Context, expected automation.RunRecord,
	apply func(*sql.Tx, *automation.RunRecord) error) error {
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	row, err := automation.GetRun(ctx, tx, expected.ID)
	if err != nil {
		return err
	}
	if row.ProofHash != expected.ProofHash || row.Generation != expected.Generation {
		return registry.ErrGeneration
	}
	if err := currentAutomationRun(ctx, tx, row); err != nil {
		return err
	}
	if err := apply(tx, &row); err != nil {
		return err
	}
	if err := automation.SaveRun(ctx, tx, row); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) callGuestAutomation(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, run automation.RunRecord, check func(context.Context) error) error {
	ctx, _, err := s.machineComposioScope(r.Context(), run.MachineID)
	if err != nil {
		return err
	}
	r = r.WithContext(ctx)
	switch r.PathValue("method") {
	case "preflight":
		var input automation.Preflight
		if err := enrollmentJSON(w, r, &input, 512<<10); err != nil {
			return err
		}
		return s.preflightAutomation(w, r, run, input)
	case "settle":
		var input struct {
			Registrations []automation.Registration `json:"registrations"`
			Source        automation.SourceBundle   `json:"source"`
		}
		if err := enrollmentJSON(w, r, &input, 512<<10); err != nil {
			return err
		}
		return s.settleAutomation(w, r, run, input.Registrations, input.Source)
	case "tool":
		var input struct {
			Toolkit      string          `json:"toolkit"`
			Alias        string          `json:"alias"`
			Slug         string          `json:"slug"`
			SchemaHash   string          `json:"schema_hash"`
			InvocationID string          `json:"invocation_id"`
			Args         json.RawMessage `json:"args"`
		}
		if err := enrollmentJSON(w, r, &input, 1<<20); err != nil {
			return err
		}
		if !automationDependencyBound(run, input.Toolkit, input.Alias) {
			return auth.ErrForbidden
		}
		scope := composio.JobToolScope{PrincipalID: run.PrincipalID, JobID: automationRouteID(run, input.Toolkit, input.Alias),
			Generation: run.Generation, ControlEpoch: run.ControlEpoch, InvocationID: input.InvocationID}
		result, err := s.automation.tools.ExecuteJobTool(ctx, scope, input.Toolkit, input.Slug, input.SchemaHash, input.Args)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, result)
	case "machine-toolkit", "machine-tool":
		return s.automationMachineTool(w, r, run, check)
	case "schedule":
		var input struct {
			NextAt map[string]time.Time `json:"next_at"`
		}
		if err := enrollmentJSON(w, r, &input, 64<<10); err != nil {
			return err
		}
		return s.reportAutomationSchedule(w, r, run, input.NextAt)
	case "pending":
		var input struct {
			Limit int `json:"limit"`
		}
		if err := enrollmentJSON(w, r, &input, 4096); err != nil {
			return err
		}
		return s.claimAutomationDeliveries(w, r, run, input.Limit)
	case "ack":
		var input struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		}
		if err := enrollmentJSON(w, r, &input, 4096); err != nil {
			return err
		}
		return s.finishAutomationDelivery(w, r, run, input.ID, input.Reason)
	case "device":
		return s.automationDevice(w, r, peer, run)
	default:
		return registry.ErrNotFound
	}
}

func automationRouteID(run automation.RunRecord, toolkit, alias string) string {
	return automation.RouteID(fmt.Sprintf("%s.%d", run.JobKey, run.Generation), toolkit, alias)
}

func automationDependencyBound(run automation.RunRecord, toolkit, alias string) bool {
	return slices.ContainsFunc(run.Bindings, func(d automation.Dependency) bool {
		return d.Toolkit == toolkit && d.Alias == alias && d.ConnectionID != ""
	})
}

func (s *Server) automationConnectionOwner(ctx context.Context, run automation.RunRecord) (string, error) {
	if run.GuestGrantID != "" {
		return s.Auth.GuestAutomationOwner(ctx, run.PrincipalID, run.GuestGrantID, run.MachineID)
	}
	return run.PrincipalID, nil
}

func (s *Server) resolveAutomationAccount(ctx context.Context, run automation.RunRecord, d automation.Dependency) (composio.Connection, error) {
	owner, err := s.automationConnectionOwner(ctx, run)
	if err != nil {
		return composio.Connection{}, err
	}
	if d.Alias == "" && composio.SharedOrganizationScope(ctx) {
		return composio.Connection{}, registry.ErrNotFound
	}
	if d.Alias == "" {
		conn, err := s.automation.accounts.ResolveMachineConnection(ctx, owner, run.MachineID, d.Toolkit)
		if !errors.Is(err, registry.ErrNotFound) {
			return conn, err
		}
		d.Alias = "default"
	}
	return s.automation.accounts.ResolveConnection(ctx, owner, d.Toolkit, d.Alias)
}

func (s *Server) preflightAutomation(w http.ResponseWriter, r *http.Request, run automation.RunRecord, input automation.Preflight) error {
	if run.GuestGrantID != "" && !input.AuthorizeSchedule {
		return agentFailure("CAPABILITY_UNSUPPORTED", "Upgrade the Guest automation runner to authorize scheduled work")
	}
	ctx := r.Context()
	if !automationHash.MatchString(input.SourceHash) || len(input.Bindings) > 64 || run.Settled ||
		(run.SourceHash != "" && run.SourceHash != input.SourceHash) {
		return registry.ErrInvalid
	}
	current, err := automation.GetJob(ctx, s.DB.ReadDB(), run.JobKey)
	if err == nil && current.SourceHash != "" && current.SourceHash != input.SourceHash {
		return &lifecycle.Failure{Code: "AUTOMATION_SOURCE_CHANGED", Message: "The source changed during automatic recovery. Restart the job to register a new generation"}
	}
	if err != nil && !errors.Is(err, registry.ErrNotFound) {
		return err
	}
	bindings := make([]automation.Dependency, 0, len(input.Bindings))
	blocked := false
	seen := make(map[string]bool, len(input.Bindings))
	for _, dependency := range input.Bindings {
		if !automationToolkit.MatchString(dependency.Toolkit) || dependency.Alias != "" && !automationAlias.MatchString(dependency.Alias) ||
			dependency.ConnectionID != "" || dependency.AuthorizationURL != "" {
			return registry.ErrInvalid
		}
		route := automationRouteID(run, dependency.Toolkit, dependency.Alias)
		if seen[route] {
			return registry.ErrInvalid
		}
		seen[route] = true
		conn, err := s.resolveAutomationAccount(ctx, run, dependency)
		if err == nil {
			dependency.ConnectionID = conn.ID
		} else if errors.Is(err, registry.ErrNotFound) || errors.Is(err, composio.ErrConnectionInactive) ||
			errors.Is(err, composio.ErrProjectUnconfigured) || errors.Is(err, composio.ErrProviderUnavailable) {
			blocked = true
			dependency.AuthorizationURL = conn.RedirectURL
			if !composio.SharedOrganizationScope(ctx) && dependency.AuthorizationURL == "" && (errors.Is(err, registry.ErrNotFound) || errors.Is(err, composio.ErrConnectionInactive)) {
				alias := dependency.Alias
				if alias == "" {
					alias = "default"
				}
				key := automation.RouteID(run.ID, dependency.Toolkit, alias)
				if pending, e := s.automation.accounts.StartAuthorization(ctx, run.PrincipalID, key, composio.Authorization{Toolkit: dependency.Toolkit, Alias: alias}); e == nil {
					dependency.AuthorizationURL = pending.RedirectURL
				}
			}
		} else {
			return err
		}
		bindings = append(bindings, dependency)
	}

	err = s.updateAutomationRun(ctx, run, func(tx *sql.Tx, row *automation.RunRecord) error {
		if row.SourceHash != "" && row.SourceHash != input.SourceHash {
			return registry.ErrGeneration
		}
		row.SourceHash, row.Bindings = input.SourceHash, bindings
		if blocked {
			row.JobID, row.State, row.Settled = row.JobKey, "blocked", true
			return s.saveAutomationJob(ctx, tx, *row, nil, "Authorization required")
		}
		for _, dependency := range row.Bindings {
			if _, err := tx.ExecContext(ctx, `INSERT INTO automation_routes(route_id,generation,run_id) VALUES(?,?,?)
                ON CONFLICT(route_id,generation) DO UPDATE SET run_id=excluded.run_id,retired=0`,
				automationRouteID(*row, dependency.Toolkit, dependency.Alias), row.Generation, row.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if blocked {
		s.describeAutomation(ctx, run, input.SourceHash, input.Source)
	} else {
		for _, dependency := range bindings {
			if err := s.bindAutomationAccount(ctx, run, dependency); err != nil {
				return err
			}
		}
	}
	return write(w, http.StatusOK, map[string]any{"blocked": blocked, "bindings": bindings})
}

func (s *Server) bindAutomationAccount(ctx context.Context, run automation.RunRecord, d automation.Dependency) error {
	if err := currentAutomationRun(ctx, s.DB.ReadDB(), run); err != nil {
		return err
	}
	route := automationRouteID(run, d.Toolkit, d.Alias)
	owner, err := s.automationConnectionOwner(ctx, run)
	if err != nil {
		return err
	}
	account, err := s.automation.accounts.BindJobFor(ctx, run.PrincipalID, owner, route, run.Generation, d.Toolkit, d.ConnectionID)
	if err != nil {
		return err
	}
	if account.ID != d.ConnectionID {
		return registry.ErrGeneration
	}
	if err := currentAutomationRun(ctx, s.DB.ReadDB(), run); err != nil {
		_ = s.automation.accounts.RemoveJobGeneration(ctx, run.PrincipalID, route, run.Generation)
		return err
	}
	return nil
}

func (s *Server) settleAutomation(w http.ResponseWriter, r *http.Request, run automation.RunRecord, registrations []automation.Registration, source automation.SourceBundle) error {
	ctx := r.Context()
	if len(registrations) > 128 || run.SourceHash == "" {
		return registry.ErrInvalid
	}
	if run.Settled {
		return write(w, http.StatusOK, map[string]string{"job_id": run.JobID})
	}
	// A crash retry shares the old generation and its buffered deliveries.
	// Changes to evaluated configuration must be registered by a fresh start.
	if run.Attempt > 1 {
		job, err := automation.GetJob(ctx, s.DB.ReadDB(), run.JobKey)
		if err != nil {
			return err
		}
		if !sameAutomationManifest(job.Registrations, registrations) {
			return &lifecycle.Failure{Code: "AUTOMATION_MANIFEST_CHANGED", Message: "The registered handlers changed during automatic recovery. Restart the job to register a new generation"}
		}
	}
	seen := make(map[string]bool, len(registrations))
	for i := range registrations {
		value := &registrations[i]
		if !automationRequestID.MatchString(value.ID) || seen[value.ID] || value.ProviderID != "" {
			return registry.ErrInvalid
		}
		seen[value.ID] = true
		switch value.Kind {
		case "schedule":
			if value.Spec == "" || len(value.Spec) > 160 || value.NextAt == nil || value.Toolkit != "" || value.Slug != "" {
				return registry.ErrInvalid
			}
		case "trigger":
			if !automationDependencyBound(run, value.Toolkit, value.Alias) || value.Slug == "" || value.NextAt != nil {
				return registry.ErrInvalid
			}
			provider, err := s.automation.accounts.RegisterTrigger(ctx, run.PrincipalID, composio.TriggerSpec{
				JobID: automationRouteID(run, value.Toolkit, value.Alias), JobGeneration: run.Generation, Toolkit: value.Toolkit,
				Slug: value.Slug, SchemaHash: value.SchemaHash, Config: value.Config,
			})
			if err != nil {
				return err
			}
			value.ProviderID = provider.ID
		default:
			return registry.ErrInvalid
		}
	}
	err := s.updateAutomationRun(ctx, run, func(tx *sql.Tx, row *automation.RunRecord) error {
		row.Settled = true
		if len(registrations) > 0 {
			row.JobID, row.State = row.JobKey, "background"
			return s.saveAutomationJob(ctx, tx, *row, registrations, "")
		}
		if job, err := automation.GetJob(ctx, tx, row.JobKey); err == nil && job.Enabled != nil {
			row.JobID = job.ID
			return s.saveAutomationJob(ctx, tx, *row, nil, "")
		} else if err != nil && !errors.Is(err, registry.ErrNotFound) {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM automation_jobs WHERE id=? AND generation=? AND run_id=?", row.JobKey, row.Generation, row.ID); err != nil {
			return err
		}
		row.JobID = ""
		return nil
	})
	if err != nil {
		return err
	}
	if len(registrations) > 0 {
		s.describeAutomation(ctx, run, run.SourceHash, source)
		return write(w, http.StatusOK, map[string]string{"job_id": run.JobKey})
	}
	return write(w, http.StatusOK, map[string]string{})
}

func sameAutomationManifest(a, b []automation.Registration) bool {
	if len(a) != len(b) {
		return false
	}
	for i, prior := range a {
		current := b[i]
		if prior.ID != current.ID || prior.Kind != current.Kind || prior.Spec != current.Spec ||
			prior.Toolkit != current.Toolkit || prior.Alias != current.Alias || prior.Slug != current.Slug ||
			prior.SchemaHash != current.SchemaHash || !bytes.Equal(prior.Config, current.Config) {
			return false
		}
	}
	return true
}

func (s *Server) saveAutomationJob(ctx context.Context, tx *sql.Tx, run automation.RunRecord, registrations []automation.Registration, message string) error {
	current, err := automation.GetJob(ctx, tx, run.JobKey)
	if err != nil && !errors.Is(err, registry.ErrNotFound) {
		return err
	}
	now := s.automation.now().UTC()
	job := automation.JobRecord{Job: automation.Job{ID: run.JobKey, MachineID: run.MachineID, EntryPath: run.EntryPath, Generation: run.Generation,
		State: run.State, SourceHash: run.SourceHash, SourceDeviceID: run.SourceDeviceID, SourceBinding: run.SourceBinding, EnvRevision: run.EnvRevision,
		Bindings: run.Bindings, Registrations: registrations, Attempt: run.Attempt, LastRunAt: &now, TaskID: run.TaskID,
		Error: message, Name: current.Name, Definition: current.Definition}, ScriptContent: current.ScriptContent, RunID: run.ID, Args: run.Args, PrincipalID: run.PrincipalID, CredentialID: run.CredentialID, GuestGrantID: run.GuestGrantID, SourceCredentialID: run.SourceCredentialID}
	return automation.SaveJob(ctx, tx, job)
}

func (s *Server) describeAutomation(ctx context.Context, run automation.RunRecord, hash string, source automation.SourceBundle) {
	if s.AutomationDescription != nil && source.SourceHash == hash && len(source.Files) > 0 {
		s.AutomationDescription(ctx, run.MachineID, run.JobKey, run.Generation, hash, source)
	}
}

func (s *Server) reportAutomationSchedule(w http.ResponseWriter, r *http.Request, run automation.RunRecord, updates map[string]time.Time) error {
	ctx := r.Context()
	if len(updates) > 128 || run.State != "background" {
		return registry.ErrInvalid
	}
	err := s.updateAutomationRun(ctx, run, func(tx *sql.Tx, row *automation.RunRecord) error {
		job, err := automation.GetJob(ctx, tx, row.JobKey)
		if err != nil {
			return err
		}
		for i := range job.Registrations {
			reg := &job.Registrations[i]
			if at, ok := updates[reg.ID]; ok && reg.Kind == "schedule" && (reg.NextAt == nil || reg.NextAt.Before(at)) {
				reg.NextAt = &at
			}
		}
		return automation.SaveJob(ctx, tx, job)
	})
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, map[string]bool{"updated": true})
}

func (s *Server) automationTask(ctx context.Context, b registry.Binding, run automation.RunRecord) (tasks.Task, error) {
	if b.ID != run.BindingID || b.Generation != run.BindingGeneration {
		return tasks.Task{}, registry.ErrGeneration
	}
	response, err := s.Call(ctx, b, tasks.Request{Method: "status", TaskID: run.TaskID})
	if err != nil {
		return tasks.Task{}, err
	}
	t := response.Task
	if t == nil || t.ID != run.TaskID || t.Namespace != b.TaskNamespace || t.MachineID != b.MachineID ||
		t.Generation != b.Generation {
		return tasks.Task{}, registry.ErrStaleObservation
	}
	return *t, nil
}
