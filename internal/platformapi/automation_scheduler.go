package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/tasks"
)

func (s *Server) RunAutomations(ctx context.Context) {
	if s.automation == nil {
		return
	}
	defer s.automation.wakes.Wait()
	for {
		changed, release := s.DB.Watch("events")
		scan, stop := context.WithTimeout(ctx, 10*time.Second)
		now := s.automation.now().UTC()
		err := s.automationTick(scan, ctx, now)
		wait := s.nextAutomationWait(scan, s.automation.now().UTC())
		stop()
		if err != nil && ctx.Err() == nil {
			slog.Warn("automation reconciliation", "error", err)
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			release()
			return
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
		release()
	}
}

func (s *Server) nextAutomationWait(ctx context.Context, now time.Time) time.Duration {
	const maxWait = 30 * time.Second
	var activeWork bool
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM automation_deliveries WHERE state IN ('pending','claimed')
		UNION ALL
		SELECT 1 FROM automation_runs WHERE state IN ('accepted','starting','running','cancelling')
	)`).Scan(&activeWork)
	if err != nil || activeWork {
		return time.Second
	}
	var nextWake, nextAttempt sql.NullInt64
	err = s.DB.ReadDB().QueryRowContext(ctx, `SELECT
		MIN(CASE WHEN json_extract(j.body,'$.enabled')=1 THEN j.next_wake_at END),
		MIN(CASE WHEN j.state IN ('blocked','retrying') THEN COALESCE(j.next_attempt_at, 0) END)
		FROM automation_jobs j JOIN machines m ON m.id=j.machine_id WHERE m.deleted_at IS NULL`).Scan(&nextWake, &nextAttempt)
	if err != nil {
		return time.Second
	}
	wait := maxWait
	for _, ts := range []sql.NullInt64{nextWake, nextAttempt} {
		if !ts.Valid {
			continue
		}
		d := time.UnixMilli(ts.Int64).Sub(now)
		if d <= time.Second {
			return time.Second
		}
		if d < wait {
			wait = d
		}
	}
	return wait
}

func (s *Server) automationTick(ctx, runCtx context.Context, now time.Time) error {
	control, err := s.DB.Control(ctx)
	if err != nil || control.Maintenance {
		return err
	}
	if err := s.ingestAutomationDeliveries(ctx, now); err != nil {
		slog.Warn("automation event ingestion", "error", err)
	}
	if _, err := s.DB.DB().ExecContext(ctx, `UPDATE automation_deliveries SET
        state=CASE WHEN state='claimed' THEN 'unknown' ELSE 'dropped' END,
        reason=CASE WHEN state='claimed' THEN 'handler_outcome_unknown' ELSE 'delivery_expired' END,
        payload='null', updated_at=? WHERE state IN ('pending','claimed') AND expires_at<=?`, now.UnixMilli(), now.UnixMilli()); err != nil {
		return err
	}

	if err := s.reconcileAutomationRuns(ctx, now); err != nil {
		return err
	}

	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT j.body FROM automation_jobs j JOIN machines m
        ON m.id=j.machine_id JOIN runtime_bindings b ON b.id=m.current_binding_id
        WHERE m.deleted_at IS NULL AND (
            (j.next_wake_at<=? AND json_extract(j.body,'$.enabled')=1 AND j.state IN ('ready','exited','failed') AND b.power_state IN ('running','standby','hibernated')) OR
            ((j.state='blocked' OR j.state='retrying') AND (j.next_attempt_at IS NULL OR j.next_attempt_at<=?) AND
                (b.power_state='running' OR (j.state='retrying' AND b.power_state IN ('standby','hibernated')))) OR
            (j.state='background' AND b.power_state IN ('standby','hibernated') AND
                (j.next_wake_at<=? OR EXISTS(SELECT 1 FROM automation_deliveries d WHERE d.job_id=j.id AND
                    d.generation=j.generation AND d.state='pending' AND d.expires_at>?))))
        ORDER BY j.next_wake_at,j.id LIMIT 64`, now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return err
	}
	jobs, err := automation.ReadJobs(rows)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		s.scheduleAutomation(runCtx, job)
	}
	return nil
}

func (s *Server) reconcileAutomationRuns(ctx context.Context, now time.Time) error {
	const limit = 128
	state := s.automation
	state.reconcileMu.Lock()
	defer state.reconcileMu.Unlock()

	db := s.DB.ReadDB()
	// The sweep's high-water mark keeps new arrivals from postponing a wrap.
	if state.reconcileThrough == 0 {
		if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(rowid),0) FROM automation_runs").Scan(&state.reconcileThrough); err != nil {
			return err
		}
	}

	rows, err := db.QueryContext(ctx, `SELECT r.body FROM automation_runs r
        LEFT JOIN automation_jobs j ON j.id=r.job_key
        LEFT JOIN tasks t ON t.id=json_extract(r.body,'$.task_id')
        JOIN machines m ON m.id=r.machine_id
        LEFT JOIN runtime_bindings b ON b.id=m.current_binding_id
        WHERE r.id>? AND r.rowid<=? AND (r.state='running' OR (r.state='background' AND
            (j.run_id IS NULL OR j.run_id<>r.id OR j.state<>'background' OR m.deleted_at IS NOT NULL OR
            t.state IS NULL OR t.state IN ('succeeded','failed','cancelled','interrupted') OR
            (b.power_state='running' AND json_extract(t.result_json,'$.reason')='absent_from_current_guest_task_index'))) OR
            (r.state IN ('exited','failed') AND (j.generation IS NULL OR j.generation<>r.generation OR j.state NOT IN ('retrying','running','background')) AND
            EXISTS(SELECT 1 FROM automation_routes ar WHERE ar.run_id=r.id AND ar.retired=0)))
        ORDER BY r.id LIMIT ?`, state.reconcileAfter, state.reconcileThrough, limit)
	if err != nil {
		return err
	}
	runs, err := automation.ReadRuns(rows)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.reconcileAutomationRun(ctx, run, now)
		state.reconcileAfter = run.ID
	}
	if len(runs) < limit {
		state.reconcileAfter, state.reconcileThrough = "", 0
	}
	return nil
}

func (s *Server) automationActor(ctx context.Context, id, credential, guestGrant, machine string) (auth.Principal, error) {
	if guestGrant != "" {
		return s.Auth.GuestAutomationActor(ctx, id, guestGrant, machine)
	}
	p := auth.Principal{ID: id, CredentialID: credential}
	var scope []byte
	err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT scope_json FROM credentials WHERE id=? AND principal_id=?", credential, id).Scan(&scope)
	if errors.Is(err, sql.ErrNoRows) {
		return p, auth.ErrUnauthenticated
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(scope, &p.Scope); err != nil {
		return p, err
	}
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return p, err
	}
	return p, s.CheckAccessPrincipal(ctx, p, machine)
}

func (s *Server) markAutomationAuthExpired(ctx context.Context, job automation.JobRecord) error {
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	row, err := automation.GetJob(ctx, tx, job.ID)
	if err != nil {
		return err
	}
	if row.Generation != job.Generation || row.CredentialID != job.CredentialID || row.GuestGrantID != job.GuestGrantID {
		return registry.ErrGeneration
	}
	if row.State == "auth_expired" || row.State == "paused" || row.State == "exited" {
		return nil
	}
	if row.Enabled != nil {
		disabled := false
		row.Enabled = &disabled
	}
	row.State = "auth_expired"
	row.Error = "automation credential expired or revoked; re-enable to refresh credentials"
	row.NextScheduledAt = nil
	row.NextAttemptAt = nil
	if err := automation.SaveJob(ctx, tx, row); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) automationAccess(ctx context.Context, p auth.Principal, machine, guestGrant string,
	check func(context.Context) error) (registry.Binding, func(), error) {
	if guestGrant != "" {
		return s.AccessGuest(ctx, p, machine, check)
	}
	return s.AccessAt(ctx, p, machine, lifecycle.AccessEndpoint{Trigger: "api_access", Revision: 1, Reauthorize: check})
}

func (s *Server) scheduleAutomation(parent context.Context, job automation.JobRecord) {
	if _, loaded := s.automation.active.LoadOrStore(job.MachineID, struct{}{}); loaded {
		return
	}
	select {
	case s.automation.slots <- struct{}{}:
	default:
		s.automation.active.Delete(job.MachineID)
		return
	}
	s.automation.wakes.Go(func() {
		defer func() { <-s.automation.slots; s.automation.active.Delete(job.MachineID) }()
		ctx, stop := context.WithTimeout(parent, 2*time.Minute)
		defer stop()
		p, err := s.automationActor(ctx, job.PrincipalID, job.CredentialID, job.GuestGrantID, job.MachineID)
		if err != nil {
			if errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, auth.ErrForbidden) {
				if markErr := s.markAutomationAuthExpired(ctx, job); markErr == nil {
					s.DB.Notify("events")
				}
			}
			return
		}
		check := func(ctx context.Context) error {
			row, err := automation.GetJob(ctx, s.DB.ReadDB(), job.ID)
			if err != nil {
				return err
			}
			if row.Generation != job.Generation || row.RunID != job.RunID || row.State != job.State {
				return registry.ErrGeneration
			}
			_, err = s.automationActor(ctx, job.PrincipalID, job.CredentialID, job.GuestGrantID, job.MachineID)
			return err
		}
		if err := check(ctx); err != nil {
			return
		}
		if job.State == "background" {
			_, release, err := s.automationAccess(ctx, p, job.MachineID, job.GuestGrantID, check)
			if err == nil {
				release()
			}
			return
		}

		var input automationInput
		if job.GuestGrantID != "" {
			b, release, err := s.automationAccess(ctx, p, job.MachineID, job.GuestGrantID, check)
			if err != nil {
				return
			}
			defer release()
			// Mint a dispatch-only credential for the current execution using the
			// original grant. A new grant cannot revive a revoked schedule.
			peer := guestContext(b)
			ticket, err := s.Auth.IssueAutomaticGuestCredential(ctx, peer, auth.GuestCredentialRequest{
				Action: auth.GuestAutomation, GrantID: job.GuestGrantID,
			})
			if err != nil {
				return
			}
			caller, err := s.Auth.AuthenticateGuest(ctx, peer, ticket.Token, auth.GuestAutomation, b.MachineID)
			if err != nil {
				return
			}
			input.guestGrantID = job.GuestGrantID
			input.admitGuest = func(ctx context.Context, tx *sql.Tx, op registry.Operation, replay bool) error {
				return s.Auth.AuthorizeGuestOperation(ctx, tx, peer, ticket.Token, caller, op, replay, 0)
			}
		}

		if job.State == "blocked" {
			existing, err := automation.GetRun(ctx, s.DB.ReadDB(), job.RunID)
			if err != nil {
				return
			}
			for _, binding := range job.Bindings {
				if _, err := s.resolveAutomationAccount(ctx, existing, binding); err != nil {
					s.deferBlockedAutomation(ctx, job)
					return
				}
			}
		}

		m, err := s.DB.GetMachine(ctx, job.MachineID)
		if err != nil || m.CurrentBinding == nil || m.DeletedAt != nil {
			return
		}
		control, err := s.DB.Control(ctx)
		if err != nil {
			return
		}
		key := "retry_" + job.RunID
		input.EntryPath, input.Args, input.RequestID = job.EntryPath, job.Args, key
		env := registry.MutationRequest{Epoch: control.ControlEpoch, Key: key, Scope: "POST /internal/automations/" + job.ID + "/recover"}
		if job.CronDue(s.automation.now()) {
			input.requireJob, input.due = true, job.NextScheduledAt
			input.RequestID = "cron_" + job.ID + "_" + job.NextScheduledAt.UTC().Format("20060102T150405Z")
			env.Key, env.Scope = input.RequestID, "POST /internal/automations/"+job.ID+"/cron"
			_, _ = s.acceptAutomationRun(ctx, p, job.MachineID, input, env, m.Revision, nil)
			return
		}
		_, _ = s.acceptAutomationRun(ctx, p, job.MachineID, input, env, m.Revision, &job)
	})
}

func (s *Server) deferBlockedAutomation(ctx context.Context, job automation.JobRecord) {
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	row, err := automation.GetJob(ctx, tx, job.ID)
	if err != nil || row.RunID != job.RunID || row.State != "blocked" {
		return
	}
	due := s.automation.now().Add(5 * time.Second)
	row.NextAttemptAt = &due
	if automation.SaveJob(ctx, tx, row) == nil {
		_ = tx.Commit()
	}
}

func (s *Server) reconcileAutomationRun(ctx context.Context, run automation.RunRecord, now time.Time) {
	if run.State == "exited" || run.State == "failed" {
		s.cleanupAutomationRoutes(ctx, run)
		return
	}
	m, err := s.DB.GetMachine(ctx, run.MachineID)
	if err != nil {
		return
	}
	if run.GuestGrantID != "" {
		if _, err := s.automationActor(ctx, run.PrincipalID, run.CredentialID, run.GuestGrantID, run.MachineID); err != nil {
			if errors.Is(err, auth.ErrForbidden) {
				if b := m.CurrentBinding; b != nil && b.ID == run.BindingID && b.PowerState == registry.PowerRunning {
					if err := s.cancelAutomationTask(ctx, *b, run); err != nil && !errors.Is(err, registry.ErrNotFound) {
						return
					}
				}
				s.finishAutomationRun(ctx, run, now, nil, "Guest automation grant was revoked or expired", true)
			}
			return
		}
	}
	job, jobErr := automation.GetJob(ctx, s.DB.ReadDB(), run.JobKey)
	current := jobErr == nil && job.Generation == run.Generation && job.RunID == run.ID
	obsolete := jobErr == nil && !current || run.JobID != "" && (!current || job.State == "exited" || job.State == "paused")
	if obsolete || m.DeletedAt != nil || m.CurrentBinding == nil || m.CurrentBinding.ID != run.BindingID {
		if m.CurrentBinding != nil && m.CurrentBinding.ID == run.BindingID && m.DeletedAt == nil {
			b := *m.CurrentBinding
			switch b.PowerState {
			case registry.PowerRunning:
				if err := s.cancelAutomationTask(ctx, b, run); err != nil {
					return
				}
			case registry.PowerStandby, registry.PowerHibernated:
				p, err := s.automationActor(ctx, run.PrincipalID, run.CredentialID, run.GuestGrantID, run.MachineID)
				if err != nil {
					return
				}
				call, stop := context.WithTimeout(ctx, 5*time.Second)
				b, release, err := s.automationAccess(call, p, run.MachineID, run.GuestGrantID, func(ctx context.Context) error {
					_, err := s.automationActor(ctx, run.PrincipalID, run.CredentialID, run.GuestGrantID, run.MachineID)
					return err
				})
				if err == nil {
					err = s.cancelAutomationTask(call, b, run)
					release()
				}
				stop()
				if err != nil {
					return
				}
			}
		}
		s.finishAutomationRun(ctx, run, now, nil, "", true)
		return
	}

	op, err := s.DB.GetOperation(ctx, run.OperationID)
	if err != nil || !op.Terminal() {
		return
	}
	if op.Effect != registry.EffectApplied {
		var detail struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(op.Error, &detail)
		message := detail.Code
		if detail.Message != "" {
			message += ": " + detail.Message
		}
		if message == "" {
			message = "Automation Task start did not apply"
		}
		s.finishAutomationRun(ctx, run, now, nil, message, false)
		return
	}
	if m.CurrentBinding.PowerState != registry.PowerRunning {
		return
	}
	var raw []byte
	err = s.DB.ReadDB().QueryRowContext(ctx, "SELECT result_json FROM tasks WHERE id=?", run.TaskID).Scan(&raw)
	var task tasks.Task
	if err == nil {
		err = json.Unmarshal(raw, &task)
	}
	if err != nil || (!task.Terminal() && task.Reason != "absent_from_current_guest_task_index") {
		if run.State != "running" {
			return
		}
		task, err = s.automationTask(ctx, *m.CurrentBinding, run)
		if err != nil {
			return
		}
		if task.Terminal() {
			_ = s.observeTask(ctx, m.CurrentBinding.ID, task)
		}
	}
	if task.Terminal() || task.Reason == "absent_from_current_guest_task_index" {
		message := ""
		if task.State != "succeeded" {
			message = task.Reason
			if task.ExitCode != nil {
				message = fmt.Sprintf("Automation process exited with code %d", *task.ExitCode)
			}
			if message == "" {
				message = "Automation process failed"
			}
		}
		s.finishAutomationRun(ctx, run, now, task.ExitCode, message, false)
	}
}

func (s *Server) finishAutomationRun(ctx context.Context, run automation.RunRecord, now time.Time, code *int, message string, obsolete bool) {
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	row, err := automation.GetRun(ctx, tx, run.ID)
	if err != nil || row.State != run.State {
		return
	}
	if row.State != "running" && row.State != "background" {
		return
	}
	job, err := automation.GetJob(ctx, tx, row.JobKey)
	if err != nil && !errors.Is(err, registry.ErrNotFound) {
		return
	}
	current := err == nil && job.RunID == row.ID && job.Generation == row.Generation
	row.State, row.ExitCode, row.Error = "exited", code, message
	if message != "" {
		row.State = "failed"
	}
	if current && job.State != "paused" && job.State != "exited" {
		job.State, job.Error, job.NextAttemptAt = row.State, row.Error, nil
		// A definition that made it into the scheduler is restartable. A
		// provisional one-shot attempt never acquires that policy.
		if !obsolete && message != "" && (run.State == "background" || (job.SourceHash != "" && job.Attempt > 1)) {
			if next := automation.RetryAt(job.Attempt, now); next != nil {
				job.State, job.NextAttemptAt = "retrying", next
			}
		}
		if job.State == "retrying" {
			if _, err := tx.ExecContext(ctx, `UPDATE automation_deliveries SET state='unknown',reason='handler_outcome_unknown',payload='null',updated_at=?
                WHERE run_id=? AND state='claimed'`, now.UnixMilli(), row.ID); err != nil {
				return
			}
		} else if err := dropAutomationDeliveries(ctx, tx, job.ID, job.Generation, "job_inactive", now); err != nil {
			return
		}
		if err := automation.SaveJob(ctx, tx, job); err != nil {
			return
		}
	}
	if err := automation.SaveRun(ctx, tx, row); err != nil {
		return
	}
	if tx.Commit() == nil {
		s.cleanupAutomationRoutes(ctx, row)
	}
}

func (s *Server) cleanupAutomationRoutes(ctx context.Context, run automation.RunRecord) {
	if job, err := automation.GetJob(ctx, s.DB.ReadDB(), run.JobKey); err == nil && job.Generation == run.Generation &&
		(job.State == "retrying" || job.State == "running" || job.State == "background") {
		return // The same logical generation can still receive deliveries.
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT route_id FROM automation_routes WHERE generation=? AND run_id=? AND retired=0", run.Generation, run.ID)
	if err != nil {
		return
	}
	var routes []string
	for rows.Next() {
		var route string
		if err = rows.Scan(&route); err != nil {
			break
		}
		routes = append(routes, route)
	}
	rows.Close()
	for _, route := range routes {
		if err := s.automation.accounts.RemoveJobGeneration(ctx, run.PrincipalID, route, run.Generation); err != nil {
			continue
		}
		_, _ = s.DB.DB().ExecContext(ctx, "UPDATE automation_routes SET retired=1 WHERE route_id=? AND generation=? AND run_id=?", route, run.Generation, run.ID)
	}
}
