package lifecycle

import (
	"context"
	"encoding/json"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
	"strings"
	"sync"
	"time"
)

// monitor samples public execution state without extending user idle time.
func (e *Engine) monitor(ctx context.Context) {
	started := time.Now()
	bootID := hostBootID()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var nextBootEnvironmentSweep time.Time
	for {
		if now := time.Now(); !now.Before(nextBootEnvironmentSweep) {
			e.reapBootEnvironments(now)
			nextBootEnvironmentSweep = now.Add(time.Minute)
		}
		e.sample(ctx, started, bootID)
		if e.ReconcileSpecs != nil {
			e.ReconcileSpecs(ctx, time.Now().UTC())
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func (e *Engine) sample(ctx context.Context, started time.Time, bootID string) {
	observe := func(binding string, o registry.Observation) error {
		o.FreshFor = time.Duration(e.Config.Lifecycle.StatusStale) * time.Second
		return e.DB.ObserveMachine(ctx, binding, o)
	}

	ctl, err := e.DB.Control(ctx)
	if err != nil || ctl.Maintenance {
		return
	}
	var guestAttempts map[guestToolsKey]*guestToolsAttempt
	if e.GuestTools != nil && e.guestToolsSync.TryLock() {
		guestAttempts = e.snapshotGuestToolsAttempts()
	}
	ms, err := e.DB.ListMachines(ctx)
	if guestAttempts != nil {
		if err == nil {
			e.workers.Go(func() {
				defer e.guestToolsSync.Unlock()
				e.syncGuestTools(ctx, ms, guestAttempts)
			})
		} else {
			e.guestToolsSync.Unlock()
		}
	}
	if err != nil {
		return
	}
	hasOfficial := false
	for _, m := range ms {
		if m.CurrentBinding != nil && bindingRuntime(*m.CurrentBinding).Legacy() {
			hasOfficial = true
			break
		}
	}
	officialReady := false
	if hasOfficial {
		officialReady = readyRuntime(ctx, e.OfficialRuntime()) == nil
		if officialReady {
			_, _ = e.DB.DB().ExecContext(ctx, "UPDATE leases SET state='suspect',revision=revision+1 WHERE state='active' AND worker_revision IS NULL AND expires_at<=?", time.Now().UnixMilli())
		}
	}
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, m := range ms {
		if m.CurrentBinding == nil || m.ActiveOperationID != "" || ctx.Err() != nil {
			continue
		}
		b := *m.CurrentBinding
		custom := !bindingRuntime(b).Legacy()
		if !custom && !officialReady {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(m registry.Machine, b registry.Binding, custom bool) {
			defer func() {
				<-sem
				wg.Done()
			}()
			e.sampleMachine(ctx, started, bootID, m, b, custom, observe)
		}(m, b, custom)
	}
	wg.Wait()
}

func (e *Engine) sampleMachine(ctx context.Context, started time.Time, bootID string, m registry.Machine, b registry.Binding, custom bool, observe func(string, registry.Observation) error) {
		var expectedEpoch *int64
		if custom {
			expectedEpoch = &b.ExecutionEpoch
		}
		adapter, err := e.ForBinding(b)
		if err != nil {
			return
		}
		if custom && b.RuntimeInstanceObjectID != "" {
			var manager *tasks.Hello
			if _, ok := adapter.(rt.NativeGuestControl); ok && b.ExecutionEpoch > 0 && b.PowerState == registry.PowerRunning {
				manager = e.sampleNativeTasks(ctx, b)
			}
			if client, ok := PolicyClient(adapter, b); ok {
				if e.ReconcileWorkerLeases != nil {
					e.ReconcileWorkerLeases(ctx, b, client)
				}
				if status, err := e.ObservePolicy(ctx, b, client); err == nil {
					e.reconcilePrivateMachineDNS(ctx, m, b, adapter, status)
					if status.confirmsInactive(b) {
						_ = observe(b.ID, registry.Observation{
							ExpectedExecutionEpoch: &b.ExecutionEpoch, ExpectedPowerState: b.PowerState,
							ExpectedCaptureID: b.LastCaptureID,
						})
						return
					}
					if status.Decision != nil && status.Decision.ID != "" && status.Decision.Stage == "completed" &&
						(status.Power == "HIBERNATED" || status.Power == "STOPPED" && status.StopReason == registry.ReasonOOMPressureEvicted ||
							status.Power == "RUNNING" && status.Epoch > b.ExecutionEpoch) {
						if err := e.projectAutoPower(ctx, b, adapter, status, status.Decision.ID, ""); err == nil {
							return
						}
					}
					e.reportActivity(ctx, m, b, adapter, client, status, manager)
				}
			}
			// Public machine metadata cannot identify a native execution epoch.
			e.observeNativePower(ctx, b, adapter)
			return
		}
		o, err := adapter.Observe(ctx, b.RuntimeName)
		if err != nil {
			_ = observe(b.ID, registry.Observation{ObservedState: "unknown", Availability: "blocked", GuestManagementStatus: "unknown", ExpectedExecutionEpoch: expectedEpoch})
			return
		}
		if o.Labels["platform.binding"] != b.ID {
			_ = observe(b.ID, registry.Observation{ObservedState: "unknown", Availability: "blocked", ExpectedExecutionEpoch: expectedEpoch})
			return
		}
		if custom {
			if e.observeNativePower(ctx, b, adapter) {
				return
			}
			x := Evidence(o)
			x.ExpectedRuntimeIdentity = b.RuntimeIdentity
			x.ExpectedExecutionEpoch = expectedEpoch
			x.Availability = "blocked"
			x.GuestManagementStatus = "unknown"
			if o.Identity.Complete() {
				x.WorkloadError = o.WorkloadError
			}
			_ = observe(b.ID, x)
			return
		}
		var uncertainty string
		switch {
		case stoppedAfterHostReboot(bootID, b, o):
			uncertainty = registry.ReasonHostBootChanged
		case o.PressurePaused():
			uncertainty = "native_pressure_pause"
		case o.State == "failed" || (o.State == "stopped" && b.ObservedState == "running"):
			uncertainty = registry.ReasonNativeExecutionEnded
		}
		if uncertainty != "" {
			if err := e.recordTaskUncertainty(ctx, b, o.ObservedAt, uncertainty); err != nil {
				return
			}
		}
		x := Evidence(o)
		x.ExpectedRuntimeIdentity = b.RuntimeIdentity
		tpl, err := e.DB.GetTemplate(ctx, m.TemplateID)
		managed := err == nil && tpl.GuestRelease != ""
		idleAllowed := false
		if o.State == "running" && managed {
			res, err := e.Call(ctx, b, tasks.Request{Method: "hello"})
			if err != nil || res.Binding == nil || *res.Binding != *GuestBinding(b) || res.Hello == nil {
				x.GuestManagementStatus = "degraded"
			} else {
				x.GuestManagementStatus = "ready"
				x.GuestManagementEvidence = JSON(res.Hello)
				idleAllowed = res.Hello.Cgroup && res.Hello.Active == 0 && res.Hello.Unknown == 0 && res.Hello.Barrier == nil
				if listed, err := e.Call(ctx, b, tasks.Request{Method: "list"}); err == nil {
					for _, t := range listed.Tasks {
						if t.MachineID != m.ID || t.Namespace != b.TaskNamespace {
							idleAllowed = false
							continue
						}
						_, err = e.DB.DB().ExecContext(ctx, `UPDATE tasks SET state=?,exit_code=?,observed_at=?,result_json=? WHERE id=? AND task_namespace=? AND observed_at<=? AND EXISTS(SELECT 1 FROM machines WHERE id=? AND current_binding_id=? AND deleted_at IS NULL)`, t.State, t.ExitCode, t.ObservedAt.UnixMilli(), string(JSON(t)), t.ID, t.Namespace, t.ObservedAt.UnixMilli(), m.ID, b.ID)
						if err != nil || !t.Terminal() {
							idleAllowed = false
						}
					}
				} else {
					idleAllowed = false
				}
			}
		}
		if x.GuestManagementStatus == "ready" {
			e.refreshSSH(ctx, m, &x)
		}
		if err = observe(b.ID, x); err != nil {
			return
		}
		if time.Since(started) < time.Duration(e.Config.Lifecycle.StartupGuard)*time.Second || !idleAllowed || m.KeepRunning || m.LastUserActivityAt == nil || strings.Contains(strings.ToLower(o.StateReason), "pressure") {
			return
		}
		var policy IdlePolicy
		if json.Unmarshal(m.IdlePolicy, &policy) != nil || !policy.Enabled || time.Since(*m.LastUserActivityAt) < time.Duration(policy.Timeout)*time.Second {
			return
		}
		var n int
		if err = e.DB.ReadDB().QueryRowContext(ctx, `SELECT (SELECT count(*) FROM leases WHERE machine_id=? AND state!='released' AND binding_generation=?) + (SELECT count(*) FROM dependencies WHERE parent_binding_id=? AND kind='live_branch_resource' AND status!='released') + (SELECT count(*) FROM exec_sessions WHERE machine_id=? AND state NOT IN ('done','exited','lost','failed'))`, m.ID, b.Generation, b.ID, m.ID).Scan(&n); err != nil || n > 0 {
			return
		}
		var owner string
		if owner, err = e.DB.OwnerID(ctx); err != nil {
			return
		}
		ctl, err := e.DB.Control(ctx)
		if err != nil {
			return
		}
		e.mu.Lock()
		if e.holds[m.ID] == 0 {
			key, _ := registry.NewID("idle_")
			_, _, _ = e.DB.Accept(ctx, registry.AcceptRequest{PrincipalID: owner, Epoch: ctl.ControlEpoch, Key: key, Scope: "POST /internal/idle/" + m.ID, Kind: "idle_pause", MachineID: m.ID, ExpectedRevision: m.Revision, ExpectedGeneration: b.Generation, Heavy: true, Request: JSON(map[string]any{"reason": "idle", "last_user_activity_at": m.LastUserActivityAt})})
		}
		e.mu.Unlock()
}
