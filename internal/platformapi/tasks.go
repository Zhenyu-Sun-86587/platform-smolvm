package platformapi

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
)

type taskRequest struct {
	tasks.Spec
	TaskKey            string `json:"task_key,omitempty"`
	ExpectedGeneration int64  `json:"expected_generation,omitempty"`
	managedAgent       bool
	managedAutomation  string
	agentResumeEpoch   int64
}

type taskView struct {
	tasks.Task
	EnvironmentRevision json.RawMessage `json:"environment_revision,omitempty"`
}

func storedTaskView(raw json.RawMessage, revision string) (any, error) {
	if revision == "" {
		return raw, nil
	}
	var receipt map[string]json.RawMessage
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt == nil {
		return raw, err
	}
	receipt["environment_revision"] = json.RawMessage(revision)
	return receipt, nil
}

type taskTarget struct {
	id, machine string
	generation  int64
}

func (s *Server) taskTarget(ctx context.Context, id string) (taskTarget, error) {
	t := taskTarget{id: id}
	err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT machine_id,binding_generation FROM tasks WHERE id=?", id).Scan(&t.machine, &t.generation)
	return t, err
}

func (s *Server) acceptTaskCancel(w http.ResponseWriter, r *http.Request, p auth.Principal, t taskTarget, admit func(context.Context, *sql.Tx, registry.Operation, bool) error) error {
	var body struct {
		Grace *int `json:"grace_seconds"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	return s.accept(w, r, p, tasks.Request{Method: "cancel", TaskID: t.id, GraceSeconds: body.Grace},
		registry.AcceptRequest{Kind: "task_cancel", MachineID: t.machine, ExpectedGeneration: t.generation, AdmitGuest: admit})
}

var taskEndpoints = map[string]string{
	"GET /v1/tasks/{task}":         "status",
	"GET /v1/tasks/{task}/output":  "output",
	"POST /v1/tasks/{task}/cancel": "cancel",
}

func (s *Server) taskRoutes() {
	s.Extra["task_start"] = s.startTask
	s.Extra["task_cancel"] = s.cancelTask
	s.Recover["task_start"] = s.recoverTask
	s.Recover["task_cancel"] = s.recoverTaskCancel
	s.route("POST /v1/machines/{machine}/tasks", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		id := r.PathValue("machine")
		if err := p.Authorize("manage", id); err != nil {
			return err
		}
		return s.acceptTask(w, r, p, id, nil)
	})
	s.route("GET /v1/machines/{machine}/tasks", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		id := r.PathValue("machine")
		if err := p.Authorize("read", id); err != nil {
			return err
		}
		return s.listMachineTasks(w, r, id)
	})
	for route, method := range taskEndpoints {
		s.route(route, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			t, err := s.taskTarget(r.Context(), r.PathValue("task"))
			if err != nil {
				return err
			}
			action := auth.ActionRead
			if method == "cancel" {
				action = auth.ActionManage
			}
			if err := p.Authorize(action, t.machine); err != nil {
				return err
			}
			if method == "cancel" {
				return s.acceptTaskCancel(w, r, p, t, nil)
			}
			return s.readMachineTask(w, r, t, method, nil, nil)
		})
	}
}
func (s *Server) acceptTask(w http.ResponseWriter, r *http.Request, p auth.Principal, id string,
	admit func(context.Context, *sql.Tx, registry.Operation, bool) error) error {
	var v taskRequest
	if err := decode(r, &v); err != nil {
		return err
	}
	if err := environment.ValidateOverrides(v.Env); err != nil {
		return environmentError(err)
	}
	if _, err := tasks.HashSpec(v.Spec); err != nil || len(v.TaskKey) > 512 {
		return registry.ErrInvalid
	}
	if v.TaskKey == "" {
		v.TaskKey = r.Header.Get("Idempotency-Key")
	}
	if admit != nil && v.ExpectedGeneration < 1 {
		return registry.ErrInvalid
	}
	digest, err := s.storeEnv(v.Env)
	if err != nil {
		return err
	}
	v.Env = nil
	return s.accept(w, r, p, storedTask{taskRequest: v, EnvDigest: digest}, registry.AcceptRequest{Kind: "task_start", MachineID: id,
		ExpectedGeneration: v.ExpectedGeneration, AdmitGuest: admit})
}

func (s *Server) listMachineTasks(w http.ResponseWriter, r *http.Request, id string) error {
	rows, err := s.DB.ReadDB().QueryContext(r.Context(), "SELECT result_json,environment_revision FROM tasks WHERE machine_id=? ORDER BY id", id)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []taskView{}
	for rows.Next() {
		var raw []byte
		var t taskView
		var revision sql.NullString
		if err = rows.Scan(&raw, &revision); err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &t); err != nil {
			return err
		}
		t.EnvironmentRevision = json.RawMessage(revision.String)
		out = append(out, t)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return list(w, r, out, func(t taskView) string { return t.ID })
}

// Exec cursors and Task offsets use the same byte range. Task's original
// endpoint treats an empty parameter as omitted.
func outputRange(r *http.Request, key string, maximum int) (int64, int, error) {
	q := r.URL.Query()
	var cursor int64
	limit := 64 << 10
	var err error
	if raw := q.Get(key); raw != "" || key == "cursor" && q.Has(key) {
		cursor, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || cursor < 0 || key == "cursor" && (raw[0] < '0' || raw[0] > '9') {
			return 0, 0, registry.ErrInvalid
		}
	}
	if raw := q.Get("limit"); raw != "" || key == "cursor" && q.Has("limit") {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > maximum {
			return 0, 0, registry.ErrInvalid
		}
	}
	return cursor, limit, nil
}

func (s *Server) readMachineTask(w http.ResponseWriter, r *http.Request, t taskTarget, method string, output map[string]any, check func(context.Context) error) error {
	page, err := s.machineTask(r, t, method, output)
	if err != nil {
		return err
	}
	if check != nil {
		if err := check(r.Context()); err != nil {
			return err
		}
	}
	return write(w, http.StatusOK, page)
}

func (s *Server) machineTask(r *http.Request, t taskTarget, method string, output map[string]any) (any, error) {
	var raw []byte
	var revision string
	ctx := r.Context()
	after := r.URL.Query().Get("after_state")
	var current string
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := s.DB.Until(wait, t.machine, func() (bool, error) {
		var state string
		err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT t.state,t.result_json,coalesce(t.environment_revision,''),
			CASE WHEN m.deleted_at IS NULL AND m.binding_generation=t.binding_generation AND b.observed_state='running'
			AND (l.operation_id IS NULL OR (o.kind IN ('task_start','task_cancel') AND o.binding_id=b.id
				AND o.binding_generation=t.binding_generation AND b.runtime_instance_object_id<>''))
			THEN b.id ELSE '' END
			FROM tasks t JOIN machines m ON m.id=t.machine_id LEFT JOIN runtime_bindings b ON b.id=m.current_binding_id
			LEFT JOIN operation_locks l ON l.machine_id=m.id LEFT JOIN operations o ON o.id=l.operation_id
			WHERE t.id=? AND m.id=? AND t.binding_generation=?`, t.id, t.machine, t.generation).Scan(&state, &raw, &revision, &current)
		return current != "" || method != "status" || state != after || (tasks.Task{State: state}).Terminal(), err
	})
	if err != nil && !(errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
		return nil, err
	}
	if current == "" {
		if method == "output" {
			return nil, &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: "task output currently unavailable"}
		}
		return storedTaskView(raw, revision)
	}
	req := tasks.Request{Method: method, TaskID: t.id}
	if method == "output" {
		req.Wait = r.URL.Query().Get("wait") == "true"
		req.Stream = cmp.Or(r.URL.Query().Get("stream"), "stdout")
		req.Offset, req.Limit, err = outputRange(r, "offset", 65536)
		if err != nil {
			return nil, err
		}
	} else {
		req.AfterState = after
	}
	binding, err := s.DB.GetBinding(ctx, current)
	if err != nil {
		return nil, err
	}
	res, err := s.Call(ctx, binding, req)
	if err != nil {
		if method == "status" && after == "" {
			return storedTaskView(raw, revision)
		}
		return nil, err
	}
	if method == "status" {
		if !taskMatches(res.Task, t.id, binding) {
			return nil, errors.New("guest task receipt differs from the requested binding")
		}
		if err = s.observeTask(ctx, binding.ID, *res.Task); err != nil {
			return nil, err
		}
		return taskView{Task: *res.Task, EnvironmentRevision: json.RawMessage(revision)}, nil
	}
	o := res.Output
	if o == nil {
		return nil, errors.New("missing guest output record")
	}
	if output == nil {
		output = make(map[string]any, 7)
	}
	output["data_base64"], output["start"], output["end"], output["next"] = o.Data, o.Start, o.End, o.Next
	output["gap"], output["complete"], output["dropped"] = o.Gap, o.Complete, o.Dropped
	return output, nil
}

func (s *Server) startTask(ctx context.Context, j *lifecycle.Job) error {
	req, err := s.loadTask(j.Op.Request)
	if err != nil {
		return err
	}
	release, err := j.NativeTaskAccess(ctx)
	if err != nil {
		return err
	}
	if release != nil {
		defer release()
		if req.Spec.Cwd == "" || req.Spec.Cwd == tasks.DefaultWorkDir {
			// Previously installed System templates can predate /workspace.
			control, ok := j.Runtime.(rt.NativeGuestControl)
			if !ok {
				return rt.ErrUnsupported
			}
			result, err := control.GuestExec(ctx, j.Binding.ExecutionRef(), rt.ExecRequest{
				Command: []string{"/bin/mkdir", "-p", "--", tasks.DefaultWorkDir}, TimeoutSeconds: 5})
			if err != nil {
				return err
			}
			if result.ExitCode != 0 {
				return &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: "default task working directory is unavailable"}
			}
		}
	} else if err = j.TaskRunning(ctx, j.Intent.Stage == "task_wake"); err != nil {
		return err
	}
	id := "task_" + j.Op.ID[3:]
	requestSpecHash, err := tasks.HashSpec(req.Spec)
	if err != nil {
		return err
	}
	var priorID, priorHash string
	err = s.DB.ReadDB().QueryRowContext(ctx, "SELECT id,spec_hash FROM tasks WHERE task_namespace=? AND start_token=?", j.Binding.TaskNamespace, req.TaskKey).Scan(&priorID, &priorHash)
	if err == nil {
		if priorHash != requestSpecHash {
			return registry.ErrIdempotency
		}
		if err := j.Stage(ctx, "guest_start", priorID); err != nil {
			return err
		}
		return s.recoverTask(ctx, j)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	resolved, err := s.resolveEnvironment(ctx, j.Binding, req.Env)
	if err != nil {
		return err
	}
	var managed *tasks.ManagedPayload
	switch {
	case req.managedAgent:
		if req.agentResumeEpoch != 0 && req.agentResumeEpoch != j.Binding.ExecutionEpoch {
			return registry.ErrGeneration
		}
		managed, err = s.prepareManagedAgentTask(ctx, j.Binding, req.Env, resolved.Values)
	case req.managedAutomation != "":
		if resolved.Values == nil {
			resolved.Values = make(map[string]string, 1)
		}
		managed, err = s.prepareManagedAutomationTask(ctx, j.Binding, req.managedAutomation, resolved.Values, lifecycle.JSON(resolved.Revision))
	}
	if err != nil {
		return err
	}
	req.Env = resolved.Values
	// Only the guest needs the hash of the process spec with resolved secrets.
	specHash, err := tasks.HashSpec(req.Spec)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	intent := tasks.Task{ID: id, MachineID: j.Op.MachineID, Generation: j.Binding.Generation, Namespace: j.Binding.TaskNamespace, State: "unknown", Reason: "awaiting_guest_receipt", CreatedAt: now, ObservedAt: now}
	if err = j.StageApply(ctx, "guest_start", id, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO tasks(id,machine_id,binding_generation,task_namespace,guest_task_id,start_token,spec_hash,spec_json,state,observed_at,result_json,environment_revision)
			VALUES(?,?,?,?,?,?,?,'{}','unknown',?,?,?)`, id, j.Op.MachineID, j.Binding.Generation, j.Binding.TaskNamespace, id, req.TaskKey, requestSpecHash, now.UnixMilli(), string(lifecycle.JSON(intent)), string(lifecycle.JSON(resolved.Revision)))
		return err
	}); err != nil {
		return err
	}
	res, err := s.Call(ctx, j.Binding, tasks.Request{Method: "start", StartToken: req.TaskKey, TaskID: id, Spec: &req.Spec, SpecHash: specHash, OperationID: j.Op.ID, ManagedPayload: managed})
	if err != nil {
		var rpc *tasks.RPCError
		if !errors.As(err, &rpc) || rpc.Code == "OUTCOME_UNKNOWN" {
			j.Written = true
		} else if _, cleanupErr := s.DB.DB().ExecContext(ctx, "DELETE FROM tasks WHERE id=? AND task_namespace=? AND state='unknown'", id, j.Binding.TaskNamespace); cleanupErr != nil {
			j.Written = true
			return cleanupErr
		}
		return err
	}
	j.Written = true
	return s.taskReceipt(ctx, j, id, req, requestSpecHash, lifecycle.JSON(resolved.Revision), res.Task)
}
func (s *Server) recoverTask(ctx context.Context, j *lifecycle.Job) error {
	if j.Intent.Stage == "task_wake" && j.Op.State == registry.Dispatching {
		return s.startTask(ctx, j)
	}
	if j.Intent.Stage != "guest_start" {
		return errors.New("task dispatch identity unavailable")
	}
	if j.Intent.TaskExecution != nil && j.Binding.ExecutionRef() != *j.Intent.TaskExecution {
		return registry.ErrStaleObservation
	}
	req, err := s.loadTask(j.Op.Request)
	if err != nil {
		return err
	}
	h, err := tasks.HashSpec(req.Spec)
	if err != nil {
		return err
	}
	id := "task_" + j.Op.ID[3:]
	var prior string
	var revision sql.NullString
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT id,environment_revision FROM tasks WHERE task_namespace=? AND start_token=? AND spec_hash=?", j.Binding.TaskNamespace, req.TaskKey, h).Scan(&prior, &revision); err == nil {
		id = prior
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := s.Call(ctx, j.Binding, tasks.Request{Method: "status", TaskID: id})
	if err != nil {
		return err
	}
	return s.taskReceipt(ctx, j, id, req, h, json.RawMessage(revision.String), res.Task)
}
func taskMatches(t *tasks.Task, id string, b registry.Binding) bool {
	return t != nil && t.ID == id && t.MachineID == b.MachineID && t.Namespace == b.TaskNamespace && t.Generation == b.Generation
}

func (s *Server) taskReceipt(ctx context.Context, j *lifecycle.Job, id string, req taskRequest, specHash string, revision json.RawMessage, t *tasks.Task) error {
	if !taskMatches(t, id, j.Binding) || j.Op.MachineID != j.Binding.MachineID {
		return errors.New("guest task receipt not verified")
	}
	result := struct {
		ID                  string          `json:"task_id"`
		EnvironmentRevision json.RawMessage `json:"environment_revision,omitempty"`
	}{t.ID, revision}
	return j.Done(ctx, registry.TransitionRequest{Effect: "applied", Result: lifecycle.JSON(result), Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO tasks(id,machine_id,binding_generation,task_namespace,guest_task_id,start_token,spec_hash,spec_json,state,exit_code,observed_at,result_json)
 VALUES(?,?,?,?,?,?,?,'{}',?,?,?,?) ON CONFLICT(id) DO UPDATE SET state=excluded.state,result_json=excluded.result_json,exit_code=excluded.exit_code,observed_at=excluded.observed_at WHERE tasks.task_namespace=excluded.task_namespace AND tasks.start_token=excluded.start_token AND tasks.spec_hash=excluded.spec_hash`, t.ID, j.Op.MachineID, j.Binding.Generation, t.Namespace, t.ID, req.TaskKey, specHash, t.State, t.ExitCode, t.ObservedAt.UnixMilli(), string(lifecycle.JSON(t)))
		if err != nil {
			return err
		}
		return registry.AppendEvent(ctx, tx, "task", j.Op.MachineID, j.Op.ID, map[string]string{"task_id": t.ID, "state": t.State}, false)
	}})
}
func (s *Server) cancelTask(ctx context.Context, j *lifecycle.Job) error {
	var req tasks.Request
	if err := json.Unmarshal(j.Op.Request, &req); err != nil {
		return err
	}
	release, err := j.NativeTaskAccess(ctx)
	if err != nil {
		return err
	}
	if release != nil {
		defer release()
	}
	t, err := j.CancelGuestTask(ctx, req)
	if err != nil {
		return err
	}
	return j.Done(ctx, registry.TransitionRequest{Effect: "applied", Result: lifecycle.JSON(t)})
}

func (s *Server) recoverTaskCancel(ctx context.Context, j *lifecycle.Job) error {
	if j.Intent.Stage != "guest_cancel" || j.Intent.Target == "" ||
		(j.Intent.TaskExecution != nil && j.Binding.ExecutionRef() != *j.Intent.TaskExecution) {
		return errors.New("task cancellation has no confirmed original execution")
	}
	response, err := s.Call(ctx, j.Binding, tasks.Request{Method: "status", TaskID: j.Intent.Target})
	if err != nil {
		return err
	}
	t := response.Task
	if !taskMatches(t, j.Intent.Target, j.Binding) {
		return registry.ErrGeneration
	}
	if !t.Terminal() {
		return s.cancelTask(ctx, j)
	}
	if err := s.observeTask(ctx, j.Binding.ID, *t); err != nil {
		return err
	}
	return j.Done(ctx, registry.TransitionRequest{Effect: "applied", Result: lifecycle.JSON(t)})
}

func (s *Server) observeTask(ctx context.Context, bid string, t tasks.Task) error {
	_, err := s.DB.DB().ExecContext(ctx, `UPDATE tasks SET result_json=?, observed_at=?,exit_code=?,state=? WHERE id=? AND task_namespace=? AND observed_at<=? AND EXISTS(SELECT 1 FROM machines WHERE id=? AND current_binding_id=?)`, string(lifecycle.JSON(t)), t.ObservedAt.UnixMilli(), t.ExitCode, t.State, t.ID, t.Namespace, t.ObservedAt.UnixMilli(), t.MachineID, bid)
	return err
}
