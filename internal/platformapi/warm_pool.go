package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	rt "sandbox-platform/internal/runtime"
)

type warmPoolStatus struct {
	TargetReady       int    `json:"target_ready"`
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
	s.route("PUT /v1/warm-pool/config", s.putWarmPoolConfig)
	s.route("GET /v1/warm-pool", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("read", ""); err != nil {
			return err
		}
		items, rev, err := s.listWarmPool(r.Context())
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]any{"items": items, "revision": rev})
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
		items, _, err := s.listWarmPool(r.Context())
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
		items, _, err := s.listWarmPool(r.Context())
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]any{"items": items, "matched": matched})
	})
}

func (s *Server) listWarmPool(ctx context.Context) ([]warmPoolStatus, int64, error) {
	targets, rev, err := s.WarmPoolTargets(ctx, s.DB.ReadDB())
	if err != nil {
		return nil, 0, err
	}
	items := make([]warmPoolStatus, 0, len(targets))
	var installation string
	if err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT installation_id FROM meta WHERE id=1`).Scan(&installation); err != nil {
		return nil, 0, err
	}

	for _, target := range targets {
		profile := target.WarmPoolProfile
		entry := warmPoolStatus{TargetReady: target.TargetReady,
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
		network, err := s.WarmPoolNetwork(ctx, s.DB.ReadDB(), route, profile.TemplateID)
		if err != nil || network != nil && network.Mode != rt.NativeNetwork {
			entry.Status = "unavailable"
			items = append(items, entry)
			continue
		}
		prefix := lifecycle.WarmPoolPrefixForNetwork(installation, profile, route, tpl.ImageDigest, network)
		rows, qerr := s.DB.ReadDB().QueryContext(ctx, `SELECT ready_incarnation, claimed_operation, COALESCE(ready_proof,'')
			FROM warm_pool_slots WHERE name=?1 OR name GLOB (?1||'-[1-9]*') OR name GLOB (?1||'-slot[1-7]*')`, prefix)
		if qerr != nil {
			if qerr == sql.ErrNoRows {
				items = append(items, entry)
				continue
			}
			return nil, 0, qerr
		}
		for rows.Next() {
			var readyInc, claimed, proofRaw string
			if err := rows.Scan(&readyInc, &claimed, &proofRaw); err != nil {
				_ = rows.Close()
				return nil, 0, err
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
		if err := rows.Close(); err != nil {
			return nil, 0, err
		}
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
		paused, err := s.IsWarmPoolPaused(ctx, s.DB.ReadDB(), profile)
		if err != nil {
			return nil, 0, err
		}
		switch {
		case entry.DrainingSlots > 0 || entry.ReadySlots > entry.TargetReady:
			entry.Status = "draining"
		case entry.ReadySlots == entry.TargetReady && entry.TargetReady > 0 && entry.WarmingSlots == 0:
			entry.Status = "ready"
		case entry.WarmingSlots > 0 || entry.ReadySlots > 0 && !paused:
			entry.Status = "warming"
		case paused:
			entry.Status = "reclaimed"
		default:
			entry.Status = "idle"
		}
		items = append(items, entry)
	}
	return items, rev, nil
}
