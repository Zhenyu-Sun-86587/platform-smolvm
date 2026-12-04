package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

// Access registers demand before observing the VM. The durable worker owns any
// restore beyond the life of the first connection.
func (e *Engine) Access(ctx context.Context, p auth.Principal, id string) (registry.Binding, func(), error) {
	return e.AccessAt(ctx, p, id, AccessEndpoint{Trigger: "api_access", Revision: 1})
}

// AccessGuest acquires the normal Worker wake and hold using an already
// admitted Guest caller. The caller must provide current grant attestation.
func (e *Engine) AccessGuest(ctx context.Context, principal auth.Principal, id string, reauthorize func(context.Context) error) (registry.Binding, func(), error) {
	return e.accessGuest(ctx, principal, id, "", reauthorize)
}

func (e *Engine) accessGuest(ctx context.Context, principal auth.Principal, id, operation string, reauthorize func(context.Context) error) (registry.Binding, func(), error) {
	if reauthorize == nil || principal.ID == "" || principal.CredentialID == "" {
		return registry.Binding{}, nil, auth.ErrUnauthenticated
	}
	if err := reauthorize(ctx); err != nil {
		return registry.Binding{}, nil, err
	}
	return e.AccessAt(ctx, principal, id, AccessEndpoint{Trigger: "api_access", Revision: 1,
		guest: true, operationID: operation, Reauthorize: reauthorize})
}

func (e *Engine) AccessAt(ctx context.Context, p auth.Principal, id string, entry AccessEndpoint) (registry.Binding, func(), error) {
	var zero registry.Binding
	if entry.PublicIngress {
		if entry.Reauthorize == nil || p.ID != "" || p.CredentialID != "" || entry.Trigger != "service_access" && entry.Trigger != RawIngressTrigger {
			return zero, nil, auth.ErrForbidden
		}
		if err := entry.Reauthorize(ctx); err != nil {
			return zero, nil, err
		}
	}
	ctl, err := e.DB.Control(ctx)
	if err != nil {
		return zero, nil, err
	}
	if ctl.Maintenance {
		return zero, nil, registry.ErrMaintenance
	}
	e.mu.Lock()
	if e.activeAccess >= e.Config.Gateway.MaxConnections || e.waiters[id] >= e.Config.Gateway.MaxWaiters {
		e.mu.Unlock()
		return zero, nil, &Failure{"RESOURCE_EXHAUSTED", "too many concurrent access requests"}
	}
	e.holds[id]++
	e.waiters[id]++
	e.activeAccess++
	e.mu.Unlock()
	var hostRelease func()
	release := func() {
		if hostRelease != nil {
			hostRelease()
		}
		e.mu.Lock()
		e.activeAccess--
		if e.holds[id] <= 1 {
			delete(e.holds, id)
		} else {
			e.holds[id]--
		}
		e.mu.Unlock()
	}
	var b registry.Binding
	var wakeStarted time.Time
	m, err := e.DB.GetMachine(ctx, id)
	if err == nil && m.CurrentBinding != nil {
		if entry.WakeWait != nil {
			switch m.CurrentBinding.PowerState {
			case registry.PowerStandby, registry.PowerHibernated, registry.PowerStopped:
				wakeStarted = time.Now()
			}
		}
		adapter, routeErr := e.ForBinding(*m.CurrentBinding)
		if routeErr == nil {
			routeErr = e.DB.CheckWorkerEntrance(ctx, m.CurrentBinding.WorkerID, "access")
		}
		if routeErr != nil {
			err = routeErr
		} else if client, ok := PolicyClient(adapter, *m.CurrentBinding); ok {
			b, hostRelease, err = e.workerAccess(ctx, p, *m.CurrentBinding, client, entry)
		} else if entry.guest || entry.Trigger == RawIngressTrigger {
			err = rt.ErrUnsupported
		} else {
			b, err = e.waitForRunning(ctx, p, ctl, id, entry)
		}
	} else if err == nil {
		err = registry.ErrNotFound
	}
	e.mu.Lock()
	e.waiters[id]--
	if e.waiters[id] == 0 {
		delete(e.waiters, id)
	}
	e.mu.Unlock()
	if err == nil {
		_, err = e.DB.DB().ExecContext(ctx, "UPDATE machines SET last_user_activity_at=? WHERE id=? AND current_binding_id=?", time.Now().UnixMilli(), id, b.ID)
	}
	if err != nil {
		release()
		return zero, nil, err
	}
	if !wakeStarted.IsZero() {
		*entry.WakeWait = time.Since(wakeStarted)
	}
	return b, release, nil
}
func (e *Engine) waitForRunning(parent context.Context, p auth.Principal, ctl registry.Control, id string, entry AccessEndpoint) (registry.Binding, error) {
	var zero registry.Binding
	ctx, cancel := context.WithTimeout(parent, time.Duration(e.Config.Gateway.WaitSeconds)*time.Second)
	defer cancel()
	key, err := registry.NewID("access_")
	if err != nil {
		return zero, err
	}
	err = e.DB.Until(ctx, id, func() (bool, error) {
		if entry.PublicIngress {
			if err := entry.Reauthorize(ctx); err != nil {
				return false, err
			}
		}
		m, err := e.DB.GetMachine(ctx, id)
		if err != nil {
			return false, err
		}
		b := m.CurrentBinding
		if b == nil || m.DeletedAt != nil {
			return false, registry.ErrNotFound
		}
		if pressureEvictedBinding(*b) {
			return false, pressureEvictedFailure()
		}
		adapter, err := e.ForBinding(*b)
		if err != nil {
			return false, err
		}
		native, _ := adapter.(rt.NativeControl)
		if bindingRuntime(*b).Legacy() || b.ExecutionEpoch == 0 {
			native = nil
		}
		if native == nil {
			if err := e.AdmitRuntime(bindingRuntime(*b).BundleRoute, "access"); err != nil {
				return false, err
			}
		}
		if m.ActiveOperationID != "" {
			op, err := e.DB.GetOperation(ctx, m.ActiveOperationID)
			if err != nil {
				return false, err
			}
			if op.Kind == "idle_pause" {
				if e := e.rememberWake(ctx, op); e != nil {
					return false, e
				}
			}
			switch op.Kind {
			case rt.Wake, rt.Standby, "resume", "idle_pause", "start", "sync_keys":
				if op.State == registry.RecoveryRequired {
					return false, &Failure{"RECOVERY_REQUIRED", "pending machine operation requires observation"}
				}
			default:
				return false, &registry.ActiveOperationError{MachineID: id, OperationID: op.ID}
			}
		} else {
			state, err := verifyAccessState(ctx, *b, adapter, native)
			if err != nil {
				return false, err
			}
			switch state {
			case rt.StateRunning:
				// Mutations accepted after this point see the hold at preflight.
				latest, err := e.DB.GetMachine(ctx, id)
				if err != nil {
					return false, err
				}
				if latest.ActiveOperationID == "" && latest.CurrentBinding != nil && latest.CurrentBinding.ID == b.ID &&
					latest.CurrentBinding.ExecutionRef() == b.ExecutionRef() {
					zero = *b
					return true, nil
				}
			case rt.StatePaused, rt.StateStopped, rt.StateCreated:
				if state != rt.StatePaused && !e.Config.Lifecycle.WakeStopped {
					return false, &Failure{"SERVICE_NOT_READY", "cold wake is disabled"}
				}
				actor, reason := p.ID, "user_access"
				if entry.PublicIngress {
					if err := entry.Reauthorize(ctx); err != nil {
						return false, err
					}
					reason = "public_ingress"
					actor, err = e.DB.OwnerID(ctx)
					if err != nil {
						return false, err
					}
				}
				op, _, err := e.DB.Accept(ctx, registry.AcceptRequest{
					PrincipalID: actor, CredentialID: p.CredentialID, Epoch: ctl.ControlEpoch, Kind: rt.Wake,
					Scope: "POST /internal/access/" + id, Key: key, MachineID: id, ExpectedGeneration: b.Generation, Heavy: true,
					Request: JSON(map[string]string{"reason": reason}), AdmitRuntime: e.AdmitRuntime, AdmitNative: e.AdmitNativePower,
				})
				if err != nil && !errors.Is(err, registry.ErrOperationActive) {
					return false, err
				}
				if op.Terminal() || op.State == registry.RecoveryRequired {
					return false, &Failure{"SERVICE_NOT_READY", "wake ended without a usable execution"}
				}
			default:
				return false, &Failure{"RECOVERY_REQUIRED", "current state cannot be woken"}
			}
		}
		return false, nil
	})
	return zero, err
}

func verifyAccessState(ctx context.Context, b registry.Binding, adapter rt.Adapter, control rt.NativeControl) (rt.State, error) {
	if control != nil {
		inventory, err := control.NativeInventory(ctx, b.ExecutionRef())
		if err != nil {
			return rt.StateUnknown, err
		}
		if inventory.Execution.ExecutionRef != b.ExecutionRef() {
			return rt.StateUnknown, registry.ErrStaleObservation
		}
		switch inventory.Inventory.SourceDisposition {
		case "RUNNING":
			return rt.StateRunning, nil
		case "STANDBY":
			return rt.StatePaused, nil
		default:
			return rt.StateUnknown, nil
		}
	}
	o, err := adapter.Observe(ctx, b.RuntimeName)
	if err != nil {
		return rt.StateUnknown, err
	}
	if o.Labels["platform.binding"] != b.ID {
		return rt.StateUnknown, registry.ErrStaleObservation
	}
	if o.State == rt.StateRunning && !o.Identity.Complete() {
		return rt.StateUnknown, &Failure{"RECOVERY_REQUIRED", "runtime identity is incomplete"}
	}
	return o.State, nil
}

// rememberWake persists demand once native idle capture may be in progress.
// The successor is scheduled even if the originating HTTP connection closes.
func (e *Engine) rememberWake(ctx context.Context, op registry.Operation) error {
	if op.WakePending {
		return nil
	}
	var state string
	err := e.DB.Write(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, "SELECT state FROM operations WHERE id=?", op.ID).Scan(&state); err != nil {
			return err
		}
		switch state {
		case registry.Queued:
			_, err := e.DB.TransitionTx(ctx, tx, op.ID, registry.TransitionRequest{State: registry.Cancelled, Stage: "completed", Effect: registry.EffectNone})
			return err
		case registry.Dispatching, registry.Observing, registry.Succeeded:
			_, err := tx.ExecContext(ctx, "UPDATE operations SET wake_pending=1 WHERE id=?", op.ID)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if state == registry.Succeeded {
		return e.wakeSuccessor(ctx, op)
	}
	return nil
}
func (e *Engine) wakeSuccessor(ctx context.Context, op registry.Operation) error {
	var newer bool
	err := e.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE machine_id=? AND created_at>? AND kind IN ('pause','stop','delete','rollback','start','resume','wake'))`, op.MachineID, op.CreatedAt.UnixMilli()).Scan(&newer)
	if err != nil {
		return err
	}
	if !newer {
		m, err := e.DB.GetMachine(ctx, op.MachineID)
		if err != nil || m.ObservedState != "paused" || m.DeletedAt != nil {
			return err
		}
		_, _, err = e.DB.Accept(ctx, registry.AcceptRequest{PrincipalID: op.PrincipalID, Epoch: op.ControlEpoch, Kind: rt.Wake,
			MachineID: op.MachineID, ExpectedGeneration: op.BindingGeneration, Heavy: true, Key: op.ID,
			Scope: "POST /internal/wake-pending/" + op.MachineID, Request: JSON(map[string]string{"reason": "activity_during_idle", "pause_operation_id": op.ID})})
		if err != nil {
			return err
		}
	}
	_, err = e.DB.DB().ExecContext(ctx, "UPDATE operations SET wake_pending=0 WHERE id=?", op.ID)
	return err
}

// AccessCounts samples established access holds and callers still waiting for an execution.
func (e *Engine) AccessCounts(machine string) (int, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if machine != "" {
		return e.holds[machine] - e.waiters[machine], e.waiters[machine]
	}
	var waiting int
	for _, n := range e.waiters {
		waiting += n
	}
	return e.activeAccess - waiting, waiting
}
