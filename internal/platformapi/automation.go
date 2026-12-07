package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
)

type automationRuntime struct {
	accounts *composio.Service
	tools    *composio.ToolService
	now      func() time.Time
	active   sync.Map
	wakes    sync.WaitGroup
	slots    chan struct{}

	reconcileMu      sync.Mutex
	reconcileAfter   string
	reconcileThrough int64
}

type automationInput struct {
	requireJob         bool
	due                *time.Time
	enable             bool
	guestGrantID       string
	admitGuest         func(context.Context, *sql.Tx, registry.Operation, bool) error
	EntryPath          string   `json:"entry_path"`
	Args               []string `json:"args,omitempty"`
	RequestID          string   `json:"request_id,omitempty"`
	ExpectedGeneration int64    `json:"expected_generation,omitempty"`
}

var automationRequestID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,191}$`)

func (s *Server) RegisterAutomationRoutes(accounts *composio.Service, tools *composio.ToolService) {
	s.automation = &automationRuntime{accounts: accounts, tools: tools, now: time.Now, slots: make(chan struct{}, 8)}
	s.route("POST /v1/machines/{machine}/automations/run", s.runAutomation)
	s.route("GET /v1/machines/{machine}/automation-runs/by-request/{request}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		id := automation.RunID(r.PathValue("machine"), p.ID, r.PathValue("request"))
		return s.readAutomationRun(w, r, p, id)
	})
	s.route("GET /v1/automation-runs/{run}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return s.readAutomationRun(w, r, p, r.PathValue("run"))
	})
	s.route("GET /v1/automation-runs/{run}/logs", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		run, err := s.automationRun(r, p, r.PathValue("run"))
		if err != nil {
			return err
		}
		return s.automationLogs(w, r, run.Run, nil)
	})
	s.route("POST /v1/automations", s.createAutomation)
	s.route("GET /v1/machines/{machine}/automations", s.listAutomations)
	s.route("POST /v1/automations/{job}/run", s.restartAutomation)
	s.route("PATCH /v1/automations/{job}", s.toggleAutomation)
	s.route("GET /v1/automations", s.listAutomations)
	s.route("GET /v1/automations/{job}/deliveries", s.automationDeliveryList)
	s.route("GET /v1/automations/{job}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		job, err := s.automationJob(r, p, auth.ActionRead)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, job)
	})
	s.route("GET /v1/automations/{job}/logs", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		job, err := s.automationJob(r, p, auth.ActionRead)
		if err != nil {
			return err
		}
		return s.automationLogs(w, r, automation.Run{MachineID: job.MachineID, TaskID: job.TaskID, Generation: job.Generation}, nil)
	})
	s.route("POST /v1/automations/{job}/restart", s.restartAutomation)
	s.route("POST /v1/automations/{job}/stop", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return s.stopAutomation(w, r, p, false)
	})
	s.route("DELETE /v1/automations/{job}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return s.stopAutomation(w, r, p, true)
	})
}

func (s *Server) listAutomations(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if machine == "" {
		machine = r.URL.Query().Get("machine_id")
	}
	if machine == "" {
		machine = p.Scope.MachineID
	}
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	rows, err := s.DB.ReadDB().QueryContext(r.Context(), `SELECT j.body FROM automation_jobs j JOIN machines m
        ON m.id=j.machine_id WHERE m.deleted_at IS NULL AND (?='' OR j.machine_id=?) ORDER BY j.id`, machine, machine)
	if err != nil {
		return err
	}
	jobs, err := automation.ReadJobs(rows)
	if err != nil {
		return err
	}
	result := make([]automation.Job, 0, len(jobs))
	for _, job := range jobs {
		if job.PrincipalID == p.ID && p.Allows(auth.ActionRead, job.MachineID) {
			result = append(result, job.Job)
		}
	}
	return list(w, r, result, func(job automation.Job) string { return job.ID })
}

func (s *Server) automationJob(r *http.Request, p auth.Principal, action string) (automation.Job, error) {
	row, err := s.automationJobRecord(r, p, action)
	return row.Job, err
}

func (s *Server) automationJobRecord(r *http.Request, p auth.Principal, action string) (automation.JobRecord, error) {
	row, err := automation.GetJob(r.Context(), s.DB.ReadDB(), r.PathValue("job"))
	if err == nil && row.PrincipalID != p.ID {
		err = registry.ErrNotFound
	}
	if err == nil {
		err = p.Authorize(action, row.MachineID)
	}
	return row, err
}

func (s *Server) automationRun(r *http.Request, p auth.Principal, id string) (automation.RunRecord, error) {
	run, err := automation.GetRun(r.Context(), s.DB.ReadDB(), id)
	if err == nil && run.PrincipalID != p.ID {
		err = registry.ErrNotFound
	}
	if err == nil {
		err = p.Authorize(auth.ActionRead, run.MachineID)
	}
	return run, err
}

func (s *Server) readAutomationRun(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) error {
	run, err := s.automationRun(r, p, id)
	if err != nil {
		return err
	}
	if run.State == "running" {
		s.reconcileAutomationRun(r.Context(), run, s.automation.now())
		run, err = s.automationRun(r, p, id)
		if err != nil {
			return err
		}
	}
	return write(w, http.StatusOK, run.Run)
}

func (s *Server) automationLogs(w http.ResponseWriter, r *http.Request, run automation.Run, check func(context.Context) error) error {
	if req := r.URL.Query().Get("generation"); req != "" && req != strconv.FormatInt(run.Generation, 10) {
		return registry.ErrGeneration
	}
	if req := r.URL.Query().Get("task_id"); req != "" && req != run.TaskID {
		return registry.ErrGeneration
	}
	w.Header().Set("X-Automation-Generation", strconv.FormatInt(run.Generation, 10))
	w.Header().Set("X-Automation-Task-ID", run.TaskID)
	// A run has a Task ID as soon as its Operation is accepted. During
	// dispatch the output cursor has no committed data yet.
	t, err := s.taskTarget(r.Context(), run.TaskID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && t.machine != run.MachineID {
		return write(w, http.StatusOK, map[string]any{"data_base64": "", "start": 0, "end": 0, "next": 0,
			"complete": run.State == "failed" || run.State == "exited" || run.State == "paused", "gap": false,
			"generation": run.Generation, "task_id": run.TaskID})
	}
	if err != nil {
		return err
	}
	return s.readMachineTask(w, r, t, "output",
		map[string]any{"generation": run.Generation, "task_id": run.TaskID}, check)
}

func (s *Server) runAutomation(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	return s.runAutomationRequest(w, r, p, "", nil)
}

func (s *Server) runAutomationRequest(w http.ResponseWriter, r *http.Request, p auth.Principal,
	grantID string, admitGuest func(context.Context, *sql.Tx, registry.Operation, bool) error) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return err
	}
	var input automationInput
	if err := decode(r, &input); err != nil {
		return err
	}
	if input.RequestID == "" {
		input.RequestID = r.Header.Get("Idempotency-Key")
	}
	if !filepath.IsAbs(input.EntryPath) || !strings.HasSuffix(input.EntryPath, ".run.ts") ||
		len(input.EntryPath) > 4096 || !automationRequestID.MatchString(input.RequestID) || len(input.Args) > 128 {
		return registry.ErrInvalid
	}
	input.EntryPath = filepath.Clean(input.EntryPath)
	var rev int64
	if admitGuest == nil {
		var err error
		rev, err = revision(r)
		if err != nil {
			return err
		}
	}
	input.guestGrantID, input.admitGuest = grantID, admitGuest
	env := envelope(r, p, input)
	run, err := s.acceptAutomationRun(r.Context(), p, machine, input, env, rev, nil)
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/automation-runs/"+run.ID)
	return write(w, http.StatusAccepted, run)
}

func (s *Server) restartAutomation(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	job, err := s.automationJobRecord(r, p, auth.ActionManage)
	if err != nil {
		return err
	}
	request := r.Header.Get("Idempotency-Key")
	if !automationRequestID.MatchString(request) {
		return registry.ErrInvalid
	}
	rev, err := revision(r)
	if err != nil {
		return err
	}
	input := automationInput{requireJob: true, enable: strings.HasSuffix(r.URL.Path, "/restart"), EntryPath: job.EntryPath, Args: job.Args, RequestID: request}
	run, err := s.acceptAutomationRun(r.Context(), p, job.MachineID, input, envelope(r, p, input), rev, nil)
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/automation-runs/"+run.ID)
	return write(w, http.StatusAccepted, run)
}

func (s *Server) stopAutomation(w http.ResponseWriter, r *http.Request, p auth.Principal, remove bool) error {
	return s.stopAutomationWithAdmission(w, r, p, remove, nil)
}

func (s *Server) stopAutomationWithAdmission(w http.ResponseWriter, r *http.Request, p auth.Principal, remove bool,
	admitGuest func(context.Context, *sql.Tx) (func(), error)) error {
	id := r.PathValue("job")
	var release func()
	if admitGuest != nil {
		p.CredentialID = "" // The attested grant is verified in the mutation transaction.
		defer func() {
			if release != nil {
				release()
			}
		}()
	}
	raw, err := s.applyMutation(r, p, map[string]bool{"remove": remove}, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if admitGuest != nil {
			var err error
			release, err = admitGuest(ctx, tx)
			if err != nil {
				return registry.MutationResult{}, err
			}
		}
		current, err := automation.GetJob(ctx, tx, id)
		if err != nil {
			return registry.MutationResult{}, err
		}
		if current.PrincipalID != p.ID {
			return registry.MutationResult{}, registry.ErrNotFound
		}
		if r.Method == http.MethodPatch && current.Enabled == nil {
			return registry.MutationResult{}, registry.ErrInvalid
		}
		if err := p.Authorize(auth.ActionManage, current.MachineID); err != nil {
			return registry.MutationResult{}, err
		}
		now := s.automation.now().UTC()
		if err := dropAutomationDeliveries(ctx, tx, current.ID, current.Generation, "job_stopped", now); err != nil {
			return registry.MutationResult{}, err
		}
		if err := retireAutomationGeneration(ctx, tx, current); err != nil {
			return registry.MutationResult{}, err
		}
		current.State, current.NextAttemptAt = "exited", nil
		current.Error = ""
		if current.Enabled != nil {
			off := false
			current.Enabled = &off
			current.NextScheduledAt = nil
		}
		if remove {
			_, err = tx.ExecContext(ctx, "DELETE FROM automation_jobs WHERE id=?", current.ID)
		} else {
			err = automation.SaveJob(ctx, tx, current)
		}
		return registry.MutationResult{Response: lifecycle.JSON(current.Job)}, err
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
	return write(w, http.StatusOK, raw)
}

func retireAutomationGeneration(ctx context.Context, tx *sql.Tx, job automation.JobRecord) error {
	for _, sql := range []string{
		`DELETE FROM composio_trigger_bindings WHERE principal_id=? AND job_generation=? AND job_id IN (
		    SELECT route_id FROM automation_routes WHERE generation=? AND run_id=?)`,
		`DELETE FROM composio_job_bindings WHERE principal_id=? AND job_generation=? AND job_id IN (
		    SELECT route_id FROM automation_routes WHERE generation=? AND run_id=?)`,
	} {
		if _, err := tx.ExecContext(ctx, sql, job.PrincipalID, job.Generation, job.Generation, job.RunID); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE automation_routes SET retired=1 WHERE generation=? AND run_id=?", job.Generation, job.RunID)
	return err
}

func (s *Server) acceptAutomationRun(ctx context.Context, p auth.Principal, machine string, input automationInput,
	env registry.MutationRequest, revision int64, retry *automation.JobRecord) (automation.Run, error) {
	id := automation.RunID(machine, p.ID, input.RequestID)
	jobID := automation.JobID(machine, input.EntryPath)
	spec := tasks.Spec{Argv: append([]string{tasks.ManagedAutomationExecutable, "run", "--", input.EntryPath}, input.Args...), Cwd: filepath.Dir(input.EntryPath)}
	if _, err := tasks.HashSpec(spec); err != nil {
		return automation.Run{}, registry.ErrInvalid
	}
	m, err := s.DB.GetMachine(ctx, machine)
	if err != nil {
		return automation.Run{}, err
	}
	if m.CurrentBinding == nil || m.CurrentBinding.RuntimeInstanceObjectID == "" {
		return automation.Run{}, rt.ErrUnsupported
	}
	if input.ExpectedGeneration != 0 && input.ExpectedGeneration != m.BindingGeneration {
		return automation.Run{}, registry.ErrGeneration
	}
	body := storedTask{taskRequest: taskRequest{Spec: spec, TaskKey: id}, ManagedAutomation: id}
	credentialID := p.CredentialID
	if input.admitGuest != nil {
		credentialID = "" // Guest dispatch authority has its own credential record.
	}
	request := registry.AcceptRequest{
		PrincipalID: p.ID, CredentialID: credentialID, Epoch: env.Epoch, Key: env.Key, Scope: env.Scope, IdempotencyOrganizationID: env.OrganizationID, Kind: "task_start",
		MachineID: machine, ExpectedRevision: revision, ExpectedGeneration: m.BindingGeneration, Request: lifecycle.JSON(body),
		AdmitRuntime: s.AdmitRuntime, AdmitNative: s.AdmitNativePower, AdmitGuest: input.admitGuest,
		OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			if _, err := automation.GetRun(ctx, tx, id); !errors.Is(err, registry.ErrNotFound) {
				if err != nil {
					return err
				}
				return registry.ErrIdempotency
			}
			previous, err := automation.GetJob(ctx, tx, jobID)
			exists := err == nil
			if err != nil && !errors.Is(err, registry.ErrNotFound) {
				return err
			}
			if exists && previous.PrincipalID != p.ID {
				return auth.ErrForbidden
			}
			if input.requireJob && !exists {
				return registry.ErrNotFound
			}
			if exists && previous.Enabled != nil {
				if input.enable && !*previous.Enabled {
					on := true
					previous.Enabled = &on
					previous.NextScheduledAt, err = automationDeadline(previous.Schedule, s.automation.now())
					if err != nil {
						return err
					}
				}
				if !*previous.Enabled {
					return fmt.Errorf("%w: automation is disabled", registry.ErrConflict)
				}
				if input.due != nil {
					if !previous.CronDue(s.automation.now()) || !input.due.Equal(*previous.NextScheduledAt) {
						return registry.ErrGeneration
					}
					previous.NextScheduledAt, err = automationDeadline(previous.Schedule, s.automation.now())
					if err != nil {
						return err
					}
				}
			}
			var generation int64
			attempt := 1
			if retry != nil {
				if !exists || previous.RunID != retry.RunID || previous.Generation != retry.Generation || previous.State != retry.State {
					return registry.ErrGeneration
				}
				generation, attempt = previous.Generation, previous.Attempt
				if previous.State == "retrying" {
					attempt++
				}
			} else {
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(generation),0)+1 FROM (
                    SELECT generation FROM automation_runs WHERE job_key=? UNION ALL
                    SELECT generation FROM automation_jobs WHERE id=?)`, jobID, jobID).Scan(&generation); err != nil {
					return err
				}
			}
			source := principalBridgeSource(p)
			sourceBinding := bridgeSourceBinding(source)
			if exists {
				source = automationBridgeSource(previous.SourceDeviceID, previous.SourceCredentialID, previous.CredentialID)
				sourceBinding = previous.SourceBinding
				if sourceBinding == "unverified" && source.CredentialID != "" {
					device, err := registry.ReadDeviceByCredential(ctx, tx, p.ID, source.CredentialID, time.Now())
					if err != nil && !errors.Is(err, registry.ErrNotFound) {
						return err
					}
					if device.ID == source.DeviceID {
						sourceBinding = "bound"
					}
				}
			}
			run := automation.RunRecord{Run: automation.Run{ID: id, MachineID: machine, EntryPath: input.EntryPath, Generation: generation,
				TaskID: "task_" + strings.TrimPrefix(op.ID, "op_"), OperationID: op.ID, State: "running",
				SourceDeviceID: source.DeviceID, SourceBinding: sourceBinding},
				JobKey: jobID, Args: input.Args, PrincipalID: p.ID, CredentialID: credentialID, GuestGrantID: input.guestGrantID, SourceCredentialID: source.CredentialID,
				ControlEpoch: env.Epoch, BindingID: op.BindingID, BindingGeneration: op.BindingGeneration, Attempt: attempt}
			if exists {
				if previous.Enabled != nil {
					run.JobID = previous.ID
				}
				if retry == nil {
					if err := dropAutomationDeliveries(ctx, tx, jobID, previous.Generation, "generation_replaced", s.automation.now()); err != nil {
						return err
					}
					if err := retireAutomationGeneration(ctx, tx, previous); err != nil {
						return err
					}
					previous.SourceHash, previous.Bindings, previous.Registrations = "", nil, nil
				}
				now := s.automation.now().UTC()
				previous.Generation, previous.Attempt, previous.State, previous.RunID = generation, attempt, "running", id
				previous.TaskID, previous.Error, previous.NextAttemptAt, previous.LastRunAt = run.TaskID, "", nil, &now
				previous.CredentialID, previous.GuestGrantID = run.CredentialID, run.GuestGrantID
				previous.SourceDeviceID, previous.SourceCredentialID, previous.SourceBinding = source.DeviceID, source.CredentialID, sourceBinding
				previous.Args = input.Args
				if err = automation.SaveJob(ctx, tx, previous); err != nil {
					return err
				}
			}
			return automation.SaveRun(ctx, tx, run)
		},
	}
	_, _, err = s.DB.Accept(ctx, request)
	if err != nil {
		return automation.Run{}, err
	}
	run, err := automation.GetRun(ctx, s.DB.ReadDB(), id)
	return run.Run, err
}

func dropAutomationDeliveries(ctx context.Context, tx *sql.Tx, job string, generation int64, reason string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE automation_deliveries SET state=CASE WHEN state='claimed' THEN 'unknown' ELSE 'dropped' END,
        reason=?, payload='null', updated_at=? WHERE job_id=? AND generation=? AND state IN ('pending','claimed')`, reason, now.UnixMilli(), job, generation)
	return err
}

func (s *Server) prepareManagedAutomationTask(ctx context.Context, binding registry.Binding, id string, resolved map[string]string,
	revision json.RawMessage) (*tasks.ManagedPayload, error) {
	run, err := automation.GetRun(ctx, s.DB.ReadDB(), id)
	if err != nil {
		return nil, err
	}
	if run.MachineID != binding.MachineID || run.BindingID != binding.ID || run.BindingGeneration != binding.Generation ||
		binding.ExecutionEpoch < 1 || run.State != "running" {
		return nil, registry.ErrGeneration
	}
	// A process replaced on the same path loses its authority before the
	// successor evaluates top-level code.
	if err := s.stopPriorAutomationTasks(ctx, binding, run); err != nil {
		return nil, err
	}
	if run.JobID != "" {
		job, err := automation.GetJob(ctx, s.DB.ReadDB(), run.JobID)
		if err != nil {
			return nil, err
		}
		if job.RunID != run.ID || job.State != "running" {
			return nil, registry.ErrGeneration
		}
		if job.ScriptContent != "" {
			allowOverwrite := strings.HasPrefix(job.EntryPath, automationManagedDir+"/")
			if err := s.stageAutomationScript(ctx, binding, job, allowOverwrite); err != nil {
				return nil, err
			}
		}
	}
	proof, err := registry.NewID("arunproof_")
	if err != nil {
		return nil, err
	}
	bridgeProof, err := registry.NewID("bridge_")
	if err != nil {
		return nil, err
	}
	run.BridgeProofHash = automation.HashProof(bridgeProof)
	run.ProofHash, run.ExecutionEpoch, run.IncarnationID, run.EnvRevision = automation.HashProof(proof), binding.ExecutionEpoch, binding.IncarnationID, revision
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	current, err := automation.GetRun(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if current.State != "running" {
		return nil, registry.ErrGeneration
	}
	if err := automation.SaveRun(ctx, tx, run); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	config := automation.GuestConfig{RunID: run.ID, MachineID: run.MachineID, SourceDeviceID: run.SourceDeviceID,
		BindingID: binding.ID, BindingGeneration: binding.Generation, IncarnationID: binding.IncarnationID, ExecutionEpoch: binding.ExecutionEpoch, Proof: proof, BridgeProof: bridgeProof,
		AuthorizeSchedule: true}
	resolved[automation.ConfigEnv] = string(lifecycle.JSON(config))
	return &tasks.ManagedPayload{AutomationRunID: run.ID}, nil
}

func (s *Server) stopPriorAutomationTasks(ctx context.Context, binding registry.Binding, run automation.RunRecord) error {
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT body FROM automation_runs
        WHERE job_key=? AND id<>? AND state IN ('running','background') ORDER BY generation`, run.JobKey, run.ID)
	if err != nil {
		return err
	}
	prior, err := automation.ReadRuns(rows)
	if err != nil {
		return err
	}
	for _, previous := range prior {
		if previous.Generation > run.Generation {
			return registry.ErrGeneration
		}
		if err := s.cancelAutomationTask(ctx, binding, previous); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) cancelAutomationTask(ctx context.Context, binding registry.Binding, run automation.RunRecord) error {
	if binding.ID != run.BindingID || binding.Generation != run.BindingGeneration {
		return nil
	}
	zero := 0
	reply, err := s.Call(ctx, binding, tasks.Request{Method: "cancel", TaskID: run.TaskID, GraceSeconds: &zero, OperationID: "automation_cancel_" + run.ID})
	var refusal *tasks.RPCError
	if errors.As(err, &refusal) && refusal.Code == "NOT_FOUND" {
		return nil
	}
	if err != nil {
		return err
	}
	if reply.Task == nil || reply.Task.ID != run.TaskID {
		return registry.ErrStaleObservation
	}
	return s.observeTask(ctx, binding.ID, *reply.Task)
}
