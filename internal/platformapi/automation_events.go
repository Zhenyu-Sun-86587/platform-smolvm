package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

func (s *Server) ingestAutomationDeliveries(ctx context.Context, now time.Time) error {
	rows, err := s.automation.accounts.PendingDeliveries(ctx, 100)
	if err != nil {
		return err
	}
	for _, delivery := range rows {
		if !strings.HasPrefix(delivery.JobID, "ajr_") {
			continue
		}
		saved, err := s.ingestAutomationDelivery(ctx, now, delivery)
		if err != nil {
			return err
		}
		if saved {
			if err := s.automation.accounts.AcknowledgeDelivery(ctx, delivery.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) ingestAutomationDelivery(ctx context.Context, now time.Time, d composio.Delivery) (bool, error) {
	var found bool
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM automation_deliveries WHERE id=?)", d.ID).Scan(&found); err != nil || found {
		return found, err
	}
	var runID string
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT run_id FROM automation_routes WHERE route_id=? AND generation=?`, d.JobID, d.JobGeneration).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	run, err := automation.GetRun(ctx, s.DB.ReadDB(), runID)
	if err != nil {
		return false, err
	}
	expires := d.ReceivedAt.Add(automation.EventTTL)
	job, err := automation.GetJob(ctx, s.DB.ReadDB(), run.JobKey)
	if err != nil && !errors.Is(err, registry.ErrNotFound) {
		return false, err
	}
	reason := ""
	ids := []string{}
	switch {
	case !now.Before(expires):
		reason = "delivery_expired"
	case run.PrincipalID != d.PrincipalID || run.Generation != d.JobGeneration:
		reason = "generation_mismatch"
	case run.State == "running" && errors.Is(err, registry.ErrNotFound):
		return false, nil // Initial settlement has not committed its manifest.
	case err != nil || job.Generation != d.JobGeneration:
		reason = "generation_replaced"
	case job.State != "background" && job.State != "running" && job.State != "retrying":
		reason = "job_inactive"
	default:
		if job.State == "running" && len(job.Registrations) == 0 {
			return false, nil
		}
		for _, reg := range job.Registrations {
			if reg.Kind != "trigger" || reg.ProviderID != d.TriggerID || automationRouteID(run, reg.Toolkit, reg.Alias) != d.JobID ||
				!slices.ContainsFunc(job.Bindings, func(dep automation.Dependency) bool {
					return dep.Toolkit == reg.Toolkit && dep.Alias == reg.Alias && dep.ConnectionID == d.ConnectionID
				}) {
				continue
			}
			typeInfo, err := s.automation.accounts.ResolveTriggerSchema(ctx, reg.Toolkit, reg.Slug, reg.SchemaHash)
			if errors.Is(err, composio.ErrToolSchemaChanged) || errors.Is(err, registry.ErrNotFound) {
				reason = "event_schema_changed"
				continue
			}
			if err != nil {
				return false, nil
			} // Keep the upstream receipt until TTL or a valid schema.
			if err := typeInfo.ValidatePayload(d.Payload); err != nil {
				reason = "invalid_event_payload"
				continue
			}
			ids = append(ids, reg.ID)
		}
		if len(ids) > 0 {
			reason = ""
		} else if reason == "" {
			reason = "registration_missing"
		}
	}

	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if reason == "" {
		current, err := automation.GetJob(ctx, tx, run.JobKey)
		if err != nil && !errors.Is(err, registry.ErrNotFound) {
			return false, err
		}
		if err != nil || current.Generation != d.JobGeneration {
			reason = "generation_replaced"
		} else if current.State != "background" && current.State != "running" && current.State != "retrying" {
			reason = "job_inactive"
		}
	}
	state, payload := "pending", string(d.Payload)
	if reason != "" {
		state, payload = "dropped", "null"
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO automation_deliveries(id,job_id,generation,state,reason,expires_at,
        registration_ids,payload,event_id,provider_log_id,received_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
        ON CONFLICT(id) DO NOTHING`, d.ID, run.JobKey, d.JobGeneration, state, reason, expires.UnixMilli(),
		string(lifecycle.JSON(ids)), payload, d.EventID, d.ProviderLogID, d.ReceivedAt.UnixMilli(), now.UnixMilli())
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s *Server) claimAutomationDeliveries(w http.ResponseWriter, r *http.Request, run automation.RunRecord, limit int) error {
	if limit < 1 || limit > 32 || run.State != "background" {
		return registry.ErrInvalid
	}
	ctx := r.Context()
	result := make([]automation.Delivery, 0, limit)
	err := s.updateAutomationRun(ctx, run, func(tx *sql.Tx, row *automation.RunRecord) error {
		now := s.automation.now().UnixMilli()
		query, err := tx.QueryContext(ctx, `SELECT id,registration_ids,payload,event_id,provider_log_id,expires_at
            FROM automation_deliveries WHERE job_id=? AND generation=? AND state='pending' AND expires_at>?
            ORDER BY received_at,id LIMIT ?`, row.JobKey, row.Generation, now, limit)
		if err != nil {
			return err
		}
		for query.Next() {
			var delivery automation.Delivery
			var registrations, payload []byte
			var expires int64
			if err = query.Scan(&delivery.ID, &registrations, &payload, &delivery.EventID, &delivery.ProviderLogID, &expires); err != nil {
				break
			}
			if err = json.Unmarshal(registrations, &delivery.Registrations); err != nil {
				break
			}
			delivery.Payload = json.RawMessage(payload)
			delivery.ExpiresAt = time.UnixMilli(expires).UTC()
			result = append(result, delivery)
		}
		if queryErr := query.Err(); err == nil {
			err = queryErr
		}
		query.Close()
		if err != nil {
			return err
		}
		for _, delivery := range result {
			if _, err := tx.ExecContext(ctx, `UPDATE automation_deliveries SET state='claimed',run_id=?,updated_at=?
                WHERE id=? AND state='pending'`, row.ID, now, delivery.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, map[string]any{"items": result})
}

func (s *Server) finishAutomationDelivery(w http.ResponseWriter, r *http.Request, run automation.RunRecord, id, reason string) error {
	if !automationRequestID.MatchString(id) || (reason != "" && reason != "handler_failed" && reason != "registration_missing" && reason != "delivery_expired") {
		return registry.ErrInvalid
	}
	ctx := r.Context()
	err := s.updateAutomationRun(ctx, run, func(tx *sql.Tx, row *automation.RunRecord) error {
		result, err := tx.ExecContext(ctx, `UPDATE automation_deliveries SET state=CASE WHEN ?='delivery_expired' THEN 'dropped' ELSE 'completed' END,reason=?,payload='null',updated_at=?
            WHERE id=? AND run_id=? AND generation=? AND (state='claimed' OR (state IN ('completed','dropped') AND reason=?))`,
			reason, reason, s.automation.now().UnixMilli(), id, row.ID, row.Generation, reason)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.Join(registry.ErrNotFound, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, map[string]bool{"acknowledged": true})
}

func (s *Server) automationDeliveryList(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	job, err := s.automationJob(r, p, auth.ActionRead)
	if err != nil {
		return err
	}
	items := make([]map[string]any, 0)
	rows, err := s.DB.ReadDB().QueryContext(r.Context(), `SELECT id,event_id,provider_log_id,generation,state,reason,received_at,updated_at
        FROM automation_deliveries WHERE job_id=? ORDER BY received_at DESC,id LIMIT 100`, job.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, event, provider, state, reason string
		var generation, received, updated int64
		if err := rows.Scan(&id, &event, &provider, &generation, &state, &reason, &received, &updated); err != nil {
			return err
		}
		items = append(items, map[string]any{"id": id, "event_id": event, "provider_log_id": provider, "generation": generation,
			"state": state, "reason": reason, "received_at": time.UnixMilli(received).UTC(), "updated_at": time.UnixMilli(updated).UTC()})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return write(w, http.StatusOK, map[string]any{"items": items})
}
