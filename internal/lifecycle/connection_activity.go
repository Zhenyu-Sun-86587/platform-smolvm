package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/runtime/workerclient"
)

type connectionActivity struct {
	id, binding, principal, machine string
	execution                       workerclient.Execution
}

// The registry holds an exclusive process lock. A connection from an older
// collector session cannot still be forwarding on behalf of this installation.
func (e *Engine) registerConnection(ctx context.Context, b registry.Binding, id, principal string, scope workerclient.Execution, wakeKind string) (connectionActivity, error) {
	connection := connectionActivity{id: id, binding: b.ID, principal: principal, machine: b.MachineID, execution: scope}
	session := e.activitySession()
	if session == "" {
		return connection, errors.New("unable to identify platform activity session")
	}
	_, err := e.DB.AdmitConnectionActivity(ctx, b, id, principal, string(JSON(scope)), session, wakeKind, scope.Epoch)
	return connection, err
}

func (e *Engine) bindingPolicyClient(b registry.Binding) (workerclient.LifecycleControl, bool) {
	adapter, err := e.ForBinding(b)
	if err != nil {
		return nil, false
	}
	return PolicyClient(adapter, b)
}

func (e *Engine) queryConnections(ctx context.Context, query string, args ...any) ([]connectionActivity, error) {
	rows, err := e.DB.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []connectionActivity
	for rows.Next() {
		var c connectionActivity
		var scope string
		if err := rows.Scan(&c.id, &c.binding, &c.principal, &scope); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(scope), &c.execution); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (a connectionActivity) end(ctx context.Context, client workerclient.LifecycleControl) (protectionReceipt, error) {
	args := map[string]any{"protection_id": a.id, "principal": a.principal}
	var ack protectionReceipt
	err := client.Lifecycle(ctx, "CloseAccessProtection", a.id+"-end", a.execution, args, &ack)
	if err == nil && (ack.ID != a.id || ack.Instance != a.execution.InstanceID || ack.State != "released" || ack.Revision < 1) {
		return ack, registry.ErrConflict
	}
	return ack, err
}

func (e *Engine) closeConnection(ctx context.Context, a connectionActivity, client workerclient.LifecycleControl) {
	_, err := e.DB.DB().ExecContext(ctx, "UPDATE connection_activity SET closing=1,last_attempt=? WHERE id=?", time.Now().UnixMilli(), a.id)
	if err != nil {
		return
	}
	// Closing a protection returns the durable Worker linkage, which can be
	// recovered after a lost RequestWake reply or control-plane restart.
	proof, err := a.end(ctx, client)
	if err != nil {
		return
	}
	switch {
	case proof.Wake != "":
		err = e.DB.ObserveAccessWakeDecision(ctx, a.id, proof.Wake, proof.Revision)
	case proof.Reason == "connection closed before admission":
		err = e.DB.RecordAccessWakeClosedBeforeAdmission(ctx, a.id, a.binding)
	}
	if err == nil {
		_, _ = e.DB.DB().ExecContext(ctx, "DELETE FROM connection_activity WHERE id=? AND closing=1", a.id)
		if a.machine != "" && proof.Reason != "connection closed before admission" {
			e.recordConnectionActivity(a.machine)
		}
	}
}

func (e *Engine) connectionRelease(a connectionActivity, client workerclient.LifecycleControl) func() {
	closeConnection := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		e.closeConnection(ctx, a, client)
	}
	return sync.OnceFunc(func() {
		select {
		case e.connectionClosers <- struct{}{}:
			go func() {
				defer func() { <-e.connectionClosers }()
				closeConnection()
			}()
		default:
			// Backpressure bounds closures while preserving the durable cleanup.
			closeConnection()
		}
	})
}

func (e *Engine) recordConnectionActivity(machine string) {
	e.activityMu.Lock()
	defer e.activityMu.Unlock()
	if e.connectionActivity == nil {
		e.connectionActivity = make(map[string]int64)
	}
	e.connectionActivity[machine] = time.Now().UnixMilli()
}

func (e *Engine) flushConnectionActivity(ctx context.Context) {
	e.activityMu.Lock()
	pending := e.connectionActivity
	e.connectionActivity = nil
	e.activityMu.Unlock()
	if len(pending) == 0 || e.DB.ObserveUserActivity(ctx, pending) == nil {
		return
	}
	e.activityMu.Lock()
	defer e.activityMu.Unlock()
	if e.connectionActivity == nil {
		e.connectionActivity = pending
		return
	}
	for machine, last := range pending {
		e.connectionActivity[machine] = max(last, e.connectionActivity[machine])
	}
}

// HoldConnectionActivity protects work forwarded over a live, authenticated
// platform connection. Explicit running leases have their own owner and TTL.
func (e *Engine) HoldConnectionActivity(ctx context.Context, b registry.Binding, client workerclient.LifecycleControl, principal, reason string) (func(), error) {
	id, err := registry.NewID("access-")
	if err != nil {
		return nil, err
	}
	a, err := e.registerConnection(ctx, b, id, principal, WorkerExecution(b), "")
	if err != nil {
		return nil, err
	}
	release := e.connectionRelease(a, client)
	args := map[string]any{"protection_id": id, "principal": principal, "reason": reason}
	if err = client.Lifecycle(ctx, "AcquireActivityHold", id+"-open", a.execution, args, nil); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (e *Engine) recoverConnections(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		e.retryClosedConnections(ctx)
		e.flushConnectionActivity(ctx)
		if e.DB.ExpireDesktopLeases(ctx, time.Now()) == nil && e.ReleaseDesktopLeases != nil {
			e.ReleaseDesktopLeases(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (e *Engine) retryClosedConnections(ctx context.Context) {
	session := e.activitySession()
	if session == "" {
		return
	}
	pending, err := e.queryConnections(ctx, "SELECT id,binding_id,principal,execution_json FROM connection_activity WHERE owner_session<>? OR closing=1 ORDER BY last_attempt,id LIMIT 32", session)
	if err != nil {
		return
	}
	for _, a := range pending {
		if ctx.Err() != nil {
			return
		}
		b, err := e.DB.GetBinding(ctx, a.binding)
		if err != nil || b.RuntimeInstanceObjectID != a.execution.InstanceID {
			continue
		}
		if client, ok := e.bindingPolicyClient(b); ok {
			e.closeConnection(ctx, a, client)
		}
	}
}
