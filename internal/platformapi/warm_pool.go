package platformapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type warmPoolStatus struct {
	TemplateID        string `json:"template_id"`
	TemplateName      string `json:"template_name,omitempty"`
	RuntimeInstanceID string `json:"runtime_instance_id"`
	WorkerID          string `json:"worker_id,omitempty"`
	CPUCount          uint8  `json:"cpu_count"`
	MemoryMiB         uint32 `json:"memory_mib"`
	MemoryForkProfile string `json:"memory_fork_profile,omitempty"`
	Status            string `json:"status"`
	ReadySlots        int    `json:"ready_slots"`
	WarmingSlots      int    `json:"warming_slots"`
	DrainingSlots     int    `json:"draining_slots"`
	PreparationMS     *int64 `json:"preparation_ms,omitempty"`
}

type warmPoolActionRequest struct {
	TemplateID        string `json:"template_id,omitempty"`
	RuntimeInstanceID string `json:"runtime_instance_id,omitempty"`
}

func decodeOptionalWarmPoolAction(r *http.Request) (warmPoolActionRequest, error) {
	var req warmPoolActionRequest
	if r.Body == nil {
		return req, nil
	}
	err := decode(r, &req)
	if errors.Is(err, io.EOF) {
		return req, nil
	}
	if err != nil {
		return req, err
	}
	req.TemplateID = strings.TrimSpace(req.TemplateID)
	req.RuntimeInstanceID = strings.TrimSpace(req.RuntimeInstanceID)
	return req, nil
}

func (s *Server) registerWarmPoolRoutes() {
	s.route("GET /v1/warm-pool", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("read", ""); err != nil {
			return err
		}
		items, err := s.listWarmPool(r.Context())
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]any{"items": items})
	})
	s.route("POST /v1/warm-pool/warm", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("admin", ""); err != nil {
			return err
		}
		req, err := decodeOptionalWarmPoolAction(r)
		if err != nil {
			return err
		}
		matched, err := s.TriggerWarmPool(r.Context(), req.TemplateID, req.RuntimeInstanceID)
		if err != nil {
			return err
		}
		items, err := s.listWarmPool(r.Context())
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]any{"items": items, "matched": matched})
	})
	s.route("POST /v1/warm-pool/drain", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("admin", ""); err != nil {
			return err
		}
		req, err := decodeOptionalWarmPoolAction(r)
		if err != nil {
			return err
		}
		matched, err := s.DrainWarmPool(r.Context(), req.TemplateID, req.RuntimeInstanceID)
		if err != nil {
			return err
		}
		items, err := s.listWarmPool(r.Context())
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]any{"items": items, "matched": matched})
	})
}

func warmPoolPrefix(installation string, profile config.WarmPoolProfile, route rt.BundleRoute, image string) string {
	key := lifecycle.JSON(struct {
		Installation, Image string
		Profile             config.WarmPoolProfile
		Route               rt.BundleRoute
	}{installation, image, profile, route})
	digest := sha256.Sum256(append([]byte("keyless-golden-v1\x00"), key...))
	return fmt.Sprintf("dfwarm-%x", digest[:12])
}

func (s *Server) listWarmPool(ctx context.Context) ([]warmPoolStatus, error) {
	items := make([]warmPoolStatus, 0, len(s.Config.WarmPool))
	if len(s.Config.WarmPool) == 0 {
		return items, nil
	}
	var installation string
	_ = s.DB.ReadDB().QueryRowContext(ctx, `SELECT installation_id FROM meta WHERE id=1`).Scan(&installation)

	for _, profile := range s.Config.WarmPool {
		entry := warmPoolStatus{
			TemplateID:        profile.TemplateID,
			RuntimeInstanceID: profile.RuntimeInstanceID,
			CPUCount:          profile.CPUCount,
			MemoryMiB:         profile.MemoryMiB,
			MemoryForkProfile: profile.MemoryForkProfile,
			Status:            "warming",
		}
		tpl, err := s.DB.GetTemplate(ctx, profile.TemplateID)
		if err == nil {
			entry.TemplateName = tpl.Name
		}
		route, routeErr := s.DB.GetRuntimeRoute(ctx, profile.RuntimeInstanceID)
		if routeErr == nil {
			entry.WorkerID = route.Owner()
		}
		if err != nil || routeErr != nil || installation == "" {
			entry.Status = "unavailable"
			items = append(items, entry)
			continue
		}
		prefix := warmPoolPrefix(installation, profile, route, tpl.ImageDigest)
		rows, qerr := s.DB.ReadDB().QueryContext(ctx, `SELECT ready_incarnation, claimed_operation, COALESCE(ready_proof,'')
			FROM warm_pool_slots WHERE name=?1 OR name GLOB (?1||'-[1-9]*')`, prefix)
		if qerr != nil {
			if qerr == sql.ErrNoRows {
				items = append(items, entry)
				continue
			}
			return nil, qerr
		}
		for rows.Next() {
			var readyInc, claimed, proofRaw string
			if err := rows.Scan(&readyInc, &claimed, &proofRaw); err != nil {
				_ = rows.Close()
				return nil, err
			}
			switch {
			case claimed == "@retired":
				continue
			case claimed == "@draining":
				entry.DrainingSlots++
			case claimed == "" && readyInc != "":
				entry.ReadySlots++
				if proofRaw != "" {
					var proof struct {
						PreparationMS *int64 `json:"preparation_ms"`
					}
					if json.Unmarshal([]byte(proofRaw), &proof) == nil && proof.PreparationMS != nil {
						entry.PreparationMS = proof.PreparationMS
					}
				}
			default:
				entry.WarmingSlots++
			}
		}
		_ = rows.Close()
		switch {
		case entry.ReadySlots > 0:
			entry.Status = "ready"
		case entry.WarmingSlots > 0:
			entry.Status = "warming"
		case entry.DrainingSlots > 0:
			entry.Status = "draining"
		case s.IsWarmPoolPaused(profile):
			entry.Status = "reclaimed"
		default:
			entry.Status = "idle"
		}
		items = append(items, entry)
	}
	return items, nil
}

// Keep registry import used cleanly if future status mapping expands.
var _ = registry.LocalWorkerID
