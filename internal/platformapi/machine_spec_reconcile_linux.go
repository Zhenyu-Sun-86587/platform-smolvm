package platformapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/tasks"
)

// ReconcileMachineSpecs advances durable Spec work from a caller-provided clock.
func (s *Server) ReconcileMachineSpecs(ctx context.Context, now time.Time) {
	control, err := s.DB.Control(ctx)
	if err != nil || control.Maintenance {
		return
	}
	owner, err := s.DB.OwnerID(ctx)
	if err != nil {
		return
	}
	ids, err := s.DB.MachineSpecJobs(ctx, now)
	if err != nil {
		slog.Debug("read pending machine Specs", "error", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.reconcileMachineSpec(bounded, now.UTC(), owner, control.ControlEpoch, id)
		cancel()
		var busy *registry.ActiveOperationError
		if err != nil && !errors.As(err, &busy) && !errors.Is(err, registry.ErrConflict) && !errors.Is(err, registry.ErrRevision) {
			slog.Debug("reconcile machine Spec", "machine_id", id, "error", err)
		}
	}
}

func (s *Server) reconcileMachineSpec(ctx context.Context, now time.Time, owner, epoch, id string) error {
	m, err := s.DB.GetMachine(ctx, id)
	if err != nil || m.DeletedAt != nil {
		return err
	}
	value, err := s.DB.GetMachineSpec(ctx, id)
	if err != nil {
		return err
	}
	if value.DeleteAt != nil && !now.Before(*value.DeleteAt) {
		if m.ActiveOperationID != "" {
			return nil
		}
		return s.expireMachineSpec(ctx, now, owner, epoch, m, value)
	}
	work, err := s.DB.MachineSpecWork(ctx, id)
	if err != nil {
		return err
	}
	if work.Revision != 0 && work.OperationID == "" && m.ActiveOperationID == "" && m.CurrentBinding != nil {
		if err := s.acceptMachineSpecConfiguration(ctx, owner, epoch, m, work); err != nil {
			return err
		}
		return nil
	}
	if m.ActiveOperationID == "" && m.CurrentBinding != nil {
		if err := s.reconcileSpecNetworks(ctx, *m.CurrentBinding); err != nil {
			// Network delivery never blocks unrelated package lifecycle work.
			slog.Debug("apply Spec network memberships", "machine_id", id, "error", err)
		}
	}
	return s.reconcileMachineSpecPackages(ctx, now, epoch, m)
}

func (s *Server) acceptMachineSpecConfiguration(ctx context.Context, owner, epoch string, m registry.Machine, work registry.MachineSpecWork) error {
	var patch struct {
		patchMachine
		WaitForRunning bool `json:"machine_spec_wait_for_running,omitempty"`
	}
	if err := json.Unmarshal(work.Configure, &patch); err != nil {
		return err
	}
	if patch.WaitForRunning && m.ObservedState != "running" {
		return nil
	}
	req := registry.AcceptRequest{Kind: "configure", MachineID: m.ID, PrincipalID: owner, Epoch: epoch,
		Scope: "POST /internal/spec/configure/" + m.ID, Key: fmt.Sprint(work.Revision),
		ExpectedRevision: m.Revision, ExpectedGeneration: m.BindingGeneration, AdmitRuntime: s.AdmitRuntime,
		Request: work.Configure, Heavy: patch.Resources != nil}
	req.OnAccepted = func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
		result, err := tx.ExecContext(ctx, `UPDATE machine_spec_applications SET operation_id=?
			WHERE machine_id=? AND revision=? AND operation_id IS NULL`, op.ID, m.ID, work.Revision)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return errors.Join(registry.ErrRevision, err)
		}
		return nil
	}
	_, _, err := s.DB.Accept(ctx, req)
	return err
}

func (s *Server) reconcileSpecNetworks(ctx context.Context, b registry.Binding) error {
	policy, err := s.DB.MachineNetworkPolicy(ctx, b.MachineID)
	if err != nil || policy.Status == "applied" {
		return err
	}
	adapter, err := s.ForBinding(b)
	if err != nil || adapter == nil {
		return err
	}
	worker := workerclient.MembershipForAdapter(adapter, b.RuntimeBundleID)
	if worker == nil || b.RuntimeInstanceObjectID == "" || b.PowerState == registry.PowerHibernated {
		return nil
	}
	receipt, err := worker.ApplyMachineNetworkMembership(ctx, workerclient.NetworkMembershipRequest{
		Expected: lifecycle.WorkerExecution(b), Membership: workerclient.NetworkMembership{PolicyRevision: policy.PolicyRevision, Networks: policy.Networks},
	})
	if err != nil {
		return err
	}
	if receipt.PolicyRevision != policy.PolicyRevision || !slices.Equal(receipt.Networks, policy.Networks) {
		return registry.ErrStaleObservation
	}
	return s.DB.RecordMachineNetworkPolicy(ctx, b, policy.PolicyRevision)
}

func (s *Server) expireMachineSpec(ctx context.Context, now time.Time, owner, epoch string, m registry.Machine, value registry.MachineSpec) error {
	b := m.CurrentBinding
	kind := "delete"
	var admit func(registry.Binding, string) error
	request := lifecycle.Action{Reason: "machine_spec_delete_after", CancelTasks: true}
	if b != nil && b.RuntimeInstanceObjectID != "" {
		switch b.PowerState {
		case registry.PowerStopped:
			admit = s.AdmitNativeDelete
		case registry.PowerRunning:
			kind, admit = "stop", s.AdmitNativePower
		case registry.PowerStandby:
			kind, admit = rt.Wake, s.AdmitNativePower
			request.ExpectedPowerState = registry.PowerStandby
		case registry.PowerHibernated:
			kind = "start"
			request.ExpectedPowerState = registry.PowerHibernated
		default:
			return nil
		}
	}
	request.ExpectedGeneration = m.BindingGeneration
	req := registry.AcceptRequest{Kind: kind, MachineID: m.ID, PrincipalID: owner, Epoch: epoch,
		Scope: "POST /internal/spec/expire/" + m.ID,
		// A stopped or restored execution advances the normal machine revision.
		// A fresh attempt after a confirmed refusal is fenced to that new revision.
		Key:              fmt.Sprintf("%d-%s-%d", value.DeleteAt.UnixMilli(), kind, m.Revision),
		ExpectedRevision: m.Revision, ExpectedGeneration: m.BindingGeneration, ExpectedPowerState: request.ExpectedPowerState,
		Request: lifecycle.JSON(request), AdmitRuntime: s.AdmitRuntime, AdmitNative: admit, Heavy: kind == "start" || kind == rt.Wake}
	req.OnAccepted = func(ctx context.Context, tx *sql.Tx, _ registry.Operation) error {
		var deadline sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT delete_at FROM machine_specs WHERE machine_id=?", m.ID).Scan(&deadline); err != nil {
			return err
		}
		if !deadline.Valid || deadline.Int64 != value.DeleteAt.UnixMilli() || deadline.Int64 > now.UnixMilli() {
			return registry.ErrRevision
		}
		if _, err := tx.ExecContext(ctx, "UPDATE machine_specs SET expiry_failure=NULL WHERE machine_id=?", m.ID); err != nil {
			return err
		}
		// Expiration owns shutdown, so the platform's own package hold can
		// yield to it. User-created leases still follow delete admission.
		_, err := tx.ExecContext(ctx, `UPDATE leases SET state='released',revision=revision+1,release_reason='machine expired'
			WHERE state<>'released' AND machine_id=? AND id IN
			(SELECT 'spec-package-'||operation_id FROM machine_spec_packages WHERE machine_id=?)`, m.ID, m.ID)
		return err
	}
	_, _, err := s.DB.Accept(ctx, req)
	var busy *registry.ActiveOperationError
	if err != nil && !errors.As(err, &busy) && !errors.Is(err, registry.ErrRevision) && !errors.Is(err, registry.ErrGeneration) {
		_, _ = s.DB.DB().ExecContext(ctx, "UPDATE machine_specs SET expiry_failure=? WHERE machine_id=? AND delete_at=?", err.Error(), m.ID, value.DeleteAt.UnixMilli())
	}
	return err
}

func (s *Server) reconcileMachineSpecPackages(ctx context.Context, now time.Time, epoch string, m registry.Machine) error {
	items, err := s.DB.MachineSpecPackages(ctx, m.ID)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.State == "running" {
			return s.observeMachineSpecPackage(ctx, m, item)
		}
	}
	if m.ActiveOperationID != "" || m.CurrentBinding == nil || m.ObservedState != "running" {
		return nil
	}
	for _, item := range items {
		if !item.Selected {
			continue
		}
		switch item.State {
		case "failed":
			return nil
		case "pending":
			return s.startMachineSpecPackage(ctx, now, epoch, m, item)
		}
	}
	return nil
}

type specPackageExecution struct {
	rt.ExecutionRef
	BindingID  string `json:"binding_id"`
	Generation int64  `json:"binding_generation"`
}

func (s *Server) startMachineSpecPackage(ctx context.Context, now time.Time, epoch string, m registry.Machine, item registry.MachineSpecPackage) error {
	var principal, credential sql.NullString
	if err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT package_principal_id,package_credential_id FROM machine_specs WHERE machine_id=?`, m.ID).Scan(&principal, &credential); err != nil {
		return err
	}
	if !principal.Valid || !credential.Valid {
		return s.finishMachineSpecPackage(ctx, m.ID, item, "failed", "package dispatch requires a current authorized operator", nil, nil)
	}
	key := fmt.Sprintf("package-%s-%x-%d", m.ID, sha256.Sum256([]byte(item.Command)), item.Attempts+1)
	payload := storedTask{taskRequest: taskRequest{TaskKey: key, ExpectedGeneration: m.BindingGeneration, Spec: tasks.Spec{
		Argv: []string{"/usr/bin/timeout", "--kill-after=10s", "1800", "/bin/sh", "-c", item.Command},
		Cwd:  "/", User: "root", OutputPolicy: "truncate", OutputLimit: 64 << 10,
	}}}
	req := registry.AcceptRequest{Kind: "task_start", MachineID: m.ID, PrincipalID: principal.String,
		CredentialID: credential.String, Epoch: epoch, Scope: "POST /internal/spec/package/" + m.ID, Key: key,
		ExpectedRevision: m.Revision, ExpectedGeneration: m.BindingGeneration, Request: lifecycle.JSON(payload), AdmitRuntime: s.AdmitRuntime}
	req.OnAccepted = func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
		result, err := tx.ExecContext(ctx, `UPDATE machine_spec_packages SET state='running',attempts=attempts+1,
			started_at=?,operation_id=?,task_id=NULL,execution_json=?,stdout=NULL,stderr=NULL,error=NULL
			WHERE machine_id=? AND command=? AND state='pending' AND selected=1 AND attempts=? AND ordinal=?
			AND NOT EXISTS(SELECT 1 FROM machine_spec_packages previous WHERE previous.machine_id=machine_spec_packages.machine_id
				AND previous.selected=1 AND previous.ordinal<machine_spec_packages.ordinal AND previous.state IN ('failed','pending','running'))`,
			now.UnixMilli(), op.ID, string(lifecycle.JSON(specPackageExecution{ExecutionRef: m.CurrentBinding.ExecutionRef(), BindingID: m.CurrentBinding.ID, Generation: m.BindingGeneration})), m.ID, item.Command, item.Attempts, item.Index)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return errors.Join(registry.ErrRevision, err)
		}
		// Feed the same lifecycle activity lease monitor used by existing
		// callers. The token is never returned outside this package.
		var token [32]byte
		if _, err := rand.Read(token[:]); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO leases(id,machine_id,binding_generation,principal_id,token_hash,reason,expires_at,state)
			VALUES(?,?,?,?,?,'Spec package bootstrap',?,'active')`,
			"spec-package-"+op.ID, m.ID, m.BindingGeneration, principal.String, fmt.Sprintf("%x", sha256.Sum256(token[:])),
			now.Add(31*time.Minute).UnixMilli())
		return err
	}
	_, _, err := s.DB.Accept(ctx, req)
	if errors.Is(err, registry.ErrUnauthorized) {
		return s.finishMachineSpecPackage(ctx, m.ID, item, "failed", "package dispatch credentials expired or were revoked; retry to authorize it again", nil, nil)
	}
	return err
}

func (s *Server) observeMachineSpecPackage(ctx context.Context, m registry.Machine, item registry.MachineSpecPackage) error {
	if item.OperationID == "" {
		return s.observeSnapshotPackage(ctx, m, item)
	}
	op, err := s.DB.GetOperation(ctx, item.OperationID)
	if err != nil || !op.Terminal() {
		return err
	}
	if op.State != registry.Succeeded {
		issue := "the Guest Task could not be started"
		var detail struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(op.Error, &detail) == nil && detail.Code != "" {
			issue += " (" + detail.Code + ")"
		}
		return s.finishMachineSpecPackage(ctx, m.ID, item, "failed", issue, nil, nil)
	}
	var receipt struct {
		TaskID      string               `json:"task_id"`
		Environment environment.Revision `json:"environment_revision"`
	}
	if err := json.Unmarshal(op.Result, &receipt); err != nil {
		return err
	}
	if receipt.TaskID == "" {
		return errors.New("package Task start omitted its receipt")
	}
	if item.TaskID == "" {
		if _, err := s.DB.DB().ExecContext(ctx, `UPDATE machine_spec_packages SET task_id=?
			WHERE machine_id=? AND command=? AND operation_id=? AND state='running'`, receipt.TaskID, m.ID, item.Command, op.ID); err != nil {
			return err
		}
	}
	var raw []byte
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT result_json FROM tasks WHERE id=? AND machine_id=?", receipt.TaskID, m.ID).Scan(&raw); err != nil {
		return err
	}
	var observed tasks.Task
	if err := json.Unmarshal(raw, &observed); err != nil {
		return err
	}
	if !observed.Terminal() {
		return nil
	}
	state, issue := "done", ""
	if observed.State != "succeeded" {
		state, issue = "failed", "Guest Task "+observed.State
		if observed.ExitCode != nil {
			issue = fmt.Sprintf("Guest Task exited with status %d", *observed.ExitCode)
		}
		if observed.State == "interrupted" && item.Attempts < 3 {
			state = "pending"
		}
	}
	var stdout, stderr *string
	var execution specPackageExecution
	if m.CurrentBinding != nil && m.CurrentBinding.ID == op.BindingID && m.CurrentBinding.Generation == op.BindingGeneration && m.ObservedState == "running" &&
		json.Unmarshal(item.Execution, &execution) == nil && execution.ExecutionRef == m.CurrentBinding.ExecutionRef() {
		stdout, stderr = s.machineSpecPackageOutput(ctx, *m.CurrentBinding, receipt.TaskID, receipt.Environment)
	}
	return s.finishMachineSpecPackage(ctx, m.ID, item, state, issue, stdout, stderr)
}

func (s *Server) observeSnapshotPackage(ctx context.Context, m registry.Machine, item registry.MachineSpecPackage) error {
	b := m.CurrentBinding
	if b == nil || m.ActiveOperationID != "" || lifecycle.TaskMetadataStatus(*b) != "complete" {
		return nil
	}
	var raw []byte
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT result_json FROM tasks WHERE machine_id=? AND task_namespace=?
		AND binding_generation=? AND json_extract(result_json,'$.origin_task_id')=?
		AND json_extract(result_json,'$.origin_machine_id')=json_extract(?,'$.origin_machine_id')`,
		m.ID, b.TaskNamespace, b.Generation, item.TaskID, string(item.Execution)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return s.finishMachineSpecPackage(ctx, m.ID, item, "failed", "snapshot has no adopted Task receipt for this unfinished package; retry is available", nil, nil)
	}
	if err != nil {
		return err
	}
	var observed tasks.Task
	if err := json.Unmarshal(raw, &observed); err != nil {
		return err
	}
	if !observed.Terminal() {
		return nil
	}
	state, issue := "done", ""
	if observed.State != "succeeded" {
		state, issue = "failed", "adopted Guest Task "+observed.State
		if observed.State == "interrupted" && item.Attempts < 3 {
			state = "pending"
		}
	}
	_, err = s.DB.DB().ExecContext(ctx, `UPDATE machine_spec_packages SET state=?,error=?,task_id=?,execution_json=?
		WHERE machine_id=? AND command=? AND state='running' AND operation_id IS NULL AND task_id=?`,
		state, issue, observed.ID, string(lifecycle.JSON(specPackageExecution{ExecutionRef: b.ExecutionRef(), BindingID: b.ID, Generation: b.Generation})),
		m.ID, item.Command, item.TaskID)
	return err
}

func (s *Server) machineSpecPackageOutput(ctx context.Context, b registry.Binding, id string, revision environment.Revision) (*string, *string) {
	env, err := s.environmentStore().Machine(ctx, b.MachineID)
	if err != nil || env.Revision != revision {
		return nil, nil
	}
	resolved, err := s.environmentStore().Resolve(ctx, b.MachineID, nil)
	if err != nil || resolved.Revision != revision {
		return nil, nil
	}
	var secrets []string
	for _, entry := range env.Effective {
		if entry.Kind == environment.Secret && resolved.Values[entry.Variable] != "" {
			secrets = append(secrets, resolved.Values[entry.Variable])
		}
	}
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	read := func(stream string) *string {
		out, err := s.Call(ctx, b, tasks.Request{Method: "output", TaskID: id, Stream: stream, Limit: 64 << 10})
		if err != nil || out.Output == nil {
			return nil
		}
		data := string(out.Output.Data)
		for _, secret := range secrets {
			data = strings.ReplaceAll(data, secret, "[redacted]")
		}
		return &data
	}
	return read("stdout"), read("stderr")
}

func (s *Server) finishMachineSpecPackage(ctx context.Context, machine string, item registry.MachineSpecPackage, state, issue string, stdout, stderr *string) error {
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE machine_spec_packages SET state=?,error=?,stdout=?,stderr=?
		WHERE machine_id=? AND command=? AND state=? AND attempts=? AND COALESCE(operation_id,'')=?`,
		state, issue, stdout, stderr, machine, item.Command, item.State, item.Attempts, item.OperationID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 1 && item.OperationID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE leases SET state='released',revision=revision+1,release_reason='Spec package settled'
			WHERE id=? AND machine_id=? AND state<>'released'`, "spec-package-"+item.OperationID, machine); err != nil {
			return err
		}
	}
	return tx.Commit()
}
