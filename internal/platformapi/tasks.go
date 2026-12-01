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
	for _, suffix := range []string{"", "/output", "/cancel"} {
		method := "GET "
		if suffix == "/cancel" {
			method = "POST "
		}
		s.route(method+"/v1/tasks/{task}"+suffix, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			id := r.PathValue("task")
			var mid string
			var gen int64
			var raw []byte
			var revision sql.NullString
			err := s.DB.ReadDB().QueryRowContext(r.Context(), "SELECT machine_id,binding_generation,result_json,environment_revision FROM tasks WHERE id=?", id).Scan(&mid, &gen, &raw, &revision)
			if err != nil {
				return err
			}
			action := "read"
			if suffix == "/cancel" {
				action = "manage"
			}
			if err = p.Authorize(action, mid); err != nil {
				return err
			}
			if suffix == "/cancel" {
				var body struct {
					Grace *int `json:"grace_seconds"`
				}
				if err := decode(r, &body); err != nil {
					return err
				}
				return s.accept(w, r, p, tasks.Request{Method: "cancel", TaskID: id, GraceSeconds: body.Grace}, registry.AcceptRequest{Kind: "task_cancel", MachineID: mid, ExpectedGeneration: gen})
			}
			return s.readMachineTaskWithOutput(w, r, id, mid, gen, raw, revision.String, suffix, nil)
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

func (s *Server) readMachineTaskWithOutput(w http.ResponseWriter, r *http.Request, id, mid string, gen int64, raw []byte, revision, suffix string, output map[string]any) error {
	page, err := s.machineTask(r, id, mid, gen, raw, revision, suffix, output)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, page)
}

func (s *Server) machineTask(r *http.Request, id, mid string, gen int64, raw []byte, revision, suffix string, output map[string]any) (any, error) {
	ctx := r.Context()
	after := r.URL.Query().Get("after_state")
	var binding *registry.Binding
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := s.DB.Until(wait, mid, func() (bool, error) {
		m, err := s.DB.GetMachine(ctx, mid)
		if err != nil {
			return false, err
		}
		var state string
		var allowed bool
		var current string
		if m.CurrentBinding != nil {
			current = m.CurrentBinding.ID
		}
		err = s.DB.ReadDB().QueryRowContext(ctx, `SELECT state,result_json, ?='' OR EXISTS (
			SELECT 1 FROM operations o JOIN runtime_bindings b ON b.id=o.binding_id
			WHERE o.id=? AND b.id=?
			AND b.runtime_instance_object_id<>'' AND o.binding_generation=? AND o.kind IN ('task_start','task_cancel'))
			FROM tasks WHERE id=?`, m.ActiveOperationID, m.ActiveOperationID, current, gen, id).Scan(&state, &raw, &allowed)
		if allowed && m.BindingGeneration == gen && m.ObservedState == "running" {
			binding = m.CurrentBinding
		}
		return binding != nil || suffix != "" || state != after || (tasks.Task{State: state}).Terminal(), err
	})
	if err != nil && !(errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
		return nil, err
	}
	if binding == nil {
		if suffix == "/output" {
			return nil, &lifecycle.Failure{Code: "SERVICE_NOT_READY", Message: "task output currently unavailable"}
		}
		return storedTaskView(raw, revision)
	}
	req := tasks.Request{Method: "status", TaskID: id, AfterState: after}
	if suffix == "/output" {
		req.Method, req.Wait = "output", r.URL.Query().Get("wait") == "true"
		req.Stream = cmp.Or(r.URL.Query().Get("stream"), "stdout")
		req.Offset, req.Limit, err = outputRange(r, "offset", 65536)
		if err != nil {
			return nil, err
		}
	}
	res, err := s.Call(ctx, *binding, req)
	if err != nil {
		if suffix == "" && after == "" {
			return storedTaskView(raw, revision)
		}
		return nil, err
	}
	if suffix == "" {
		if res.Task == nil || res.Task.ID != id || res.Task.MachineID != mid ||
			res.Task.Namespace != binding.TaskNamespace || res.Task.Generation != gen {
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
	if res.Task == nil || res.Task.ID != id || res.Task.Namespace != j.Binding.TaskNamespace || res.Task.MachineID != j.Op.MachineID || res.Task.Generation != j.Binding.Generation {
		return errors.New("guest task identity mismatch")
	}
	return s.taskReceipt(ctx, j, req, requestSpecHash, lifecycle.JSON(resolved.Revision), *res.Task)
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
	if res.Task == nil || res.Task.ID != id || res.Task.Namespace != j.Binding.TaskNamespace || res.Task.MachineID != j.Op.MachineID || res.Task.Generation != j.Binding.Generation {
		return errors.New("guest task receipt not verified")
	}
	return s.taskReceipt(ctx, j, req, h, json.RawMessage(revision.String), *res.Task)
}
func (s *Server) taskReceipt(ctx context.Context, j *lifecycle.Job, req taskRequest, specHash string, revision json.RawMessage, t tasks.Task) error {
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
	if t == nil || t.MachineID != j.Binding.MachineID || t.Generation != j.Binding.Generation ||
		t.Namespace != j.Binding.TaskNamespace || t.ID != j.Intent.Target {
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
