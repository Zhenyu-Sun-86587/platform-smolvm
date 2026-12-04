package platformapi

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

func (s *Server) operationsRoutes() {
	for _, act := range []string{"retry", "reconcile", "cancel"} {
		s.route("POST /v1/operations/{op}/"+act, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			id := r.PathValue("op")
			op, err := s.DB.GetOperation(r.Context(), id)
			if err != nil {
				return err
			}
			if err = p.Authorize("manage", op.MachineID); err != nil {
				return err
			}
			var version int64
			conditional := op.Kind == rt.MigrateMachine || act == "cancel" && (rt.IsNativeFork(op.Kind) || registry.IsManagedAutomationSnapshot(op))
			if act == "retry" || conditional && r.Header.Get("If-Match") != "" {
				version, err = revision(r)
				if err != nil {
					return err
				}
			}
			var body struct{}
			if err = decode(r, &body); err != nil {
				return err
			}
			raw, err := s.applyMutation(r, p, body, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
				if op.Kind == rt.MigrateMachine {
					return s.migrationAction(ctx, tx, op, act, version)
				}
				updated, err := s.operationAction(ctx, tx, op, act, version)
				return registry.MutationResult{Response: lifecycle.JSON(updated)}, err
			})
			if err != nil {
				return err
			}
			if act == "retry" {
				w.Header().Set("Location", "/v1/operations/"+id)
				return write(w, 202, raw)
			}
			return write(w, 200, raw)
		})
	}
	for route, kind := range map[string]string{"GET /v1/operations": "", "GET /v1/restores": "restore"} {
		s.route(route, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			items, err := s.DB.ListOperations(r.Context(), kind, func(op registry.Operation) bool {
				if op.MachineID == "" {
					return op.PrincipalID == p.ID || p.Allows(auth.ActionAdmin, "")
				}
				return s.authorizeOperation(r.Context(), p, op) == nil
			})
			if err != nil {
				return err
			}
			return list(w, r, items, func(op registry.Operation) string { return op.ID })
		})
	}
	s.route("GET /v1/machines/{machine}/dependencies", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		id := r.PathValue("machine")
		if err := p.Authorize("read", id); err != nil {
			return err
		}
		if _, err := s.DB.GetMachine(r.Context(), id); err != nil {
			return err
		}
		rows, err := s.DB.ReadDB().QueryContext(r.Context(), `SELECT a.machine_id,b.machine_id,d.kind,d.status,d.observed_at FROM dependencies d JOIN runtime_bindings a ON a.id=d.parent_binding_id JOIN runtime_bindings b ON b.id=d.child_binding_id WHERE a.machine_id=? OR b.machine_id=? ORDER BY a.machine_id,b.machine_id,d.kind`, id, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		out := []map[string]any{}
		for rows.Next() {
			var a, b, kind, status string
			var at sql.NullInt64
			if err := rows.Scan(&a, &b, &kind, &status, &at); err != nil {
				return err
			}
			if !p.Allows(auth.ActionRead, a) || !p.Allows(auth.ActionRead, b) {
				continue
			}
			row := map[string]any{"parent_machine_id": a, "child_machine_id": b, "kind": kind, "status": status}
			if at.Valid {
				row["observed_at"] = time.UnixMilli(at.Int64).UTC()
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return write(w, 200, map[string]any{"items": out})
	})
}

func (s *Server) operationAction(ctx context.Context, tx *sql.Tx, op registry.Operation, act string, version int64) (registry.Operation, error) {
	step := registry.TransitionRequest{State: registry.Observing, Stage: "reconciling"}
	switch act {
	case "retry":
		if registry.IsSnapshotTransfer(op.Kind) {
			return s.DB.RetrySnapshotTransferTx(ctx, tx, op.ID, version, func(ctx context.Context, tx *sql.Tx) error { return snapshots.RetryTransfer(ctx, tx, op.ID) })
		}
		return s.RetryNativeFork(ctx, tx, op, version)
	case "reconcile":
		if op.State != registry.RecoveryRequired {
			return registry.Operation{}, registry.ErrOperationState
		}
	case "cancel":
		if rt.IsNativeFork(op.Kind) {
			return s.CancelNativeForkTx(ctx, tx, op.ID, version)
		}
		if registry.IsManagedAutomationSnapshot(op) {
			return s.CancelManagedAutomationSnapshotTx(ctx, tx, op.ID, version)
		}
		if op.Kind == "wake" {
			return registry.Operation{}, &lifecycle.Failure{Code: "OPERATION_IN_PROGRESS", Message: "shared wake remains owned by lifecycle worker"}
		}
		step = registry.TransitionRequest{State: registry.Cancelled, Stage: "completed", Effect: "none"}
		if registry.IsSnapshotTransfer(op.Kind) {
			if op.State == registry.Queued {
				step.Apply = func(ctx context.Context, tx *sql.Tx) error {
					return snapshots.FinishTransfer(ctx, tx, op.ID, "cancelled", "")
				}
			} else {
				step.State, step.Stage = registry.Observing, "cancelling_transfer"
				step.Apply = func(ctx context.Context, tx *sql.Tx) error {
					return snapshots.MarkTransferForCleanup(ctx, tx, op.ID, "cancelling", "")
				}
			}
		}
	}
	step.ExpectedVersion = op.Version
	return s.DB.TransitionTx(ctx, tx, op.ID, step)
}
