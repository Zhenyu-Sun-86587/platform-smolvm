package platformapi

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type localCapacityPolicy struct {
	CPU            float64              `json:"cpu_ratio"`
	Memory         float64              `json:"memory_ratio"`
	Storage        float64              `json:"storage_ratio"`
	Physical       placement.Resources  `json:"physical"`
	Effective      placement.Resources  `json:"effective"`
	BrokerCapacity *placement.Resources `json:"broker_capacity,omitempty"`
}

type capacityView struct {
	localCapacityPolicy
	Editable bool  `json:"editable"`
	Revision int64 `json:"revision"`
}

func (v workerView) observedBudget() (*placement.Budget, string) {
	switch sample := v.Sample.(type) {
	case *localWorkerSample:
		return &sample.Budget.Budget, sample.Source
	case *placement.Sample:
		return &sample.Budget, sample.Source
	default:
		return nil, ""
	}
}

func (s *Server) localCapacity(ctx context.Context) (localCapacityPolicy, error) {
	w, err := s.DB.GetWorker(ctx, rt.LocalWorkerID)
	if err != nil {
		return localCapacityPolicy{}, err
	}
	v, err := s.rawWorkerView(ctx, w)
	if err != nil {
		return localCapacityPolicy{}, err
	}
	budget, source := v.observedBudget()
	if budget == nil || !v.Fresh || budget.Physical == nil {
		return localCapacityPolicy{}, fmt.Errorf("%w: current local worker budget required", rt.ErrUnavailable)
	}
	physical, cap := *budget.Physical, budget.Capacity
	physical.HeavySlots, cap.HeavySlots = 0, 0
	if physical.VCPUs <= 0 || physical.MemoryMiB <= 0 || physical.StorageBytes <= 0 {
		return localCapacityPolicy{}, rt.ErrUnavailable
	}
	p := localCapacityPolicy{
		CPU:      float64(cap.VCPUs) / float64(physical.VCPUs),
		Memory:   float64(cap.MemoryMiB) / float64(physical.MemoryMiB),
		Storage:  float64(cap.StorageBytes) / float64(physical.StorageBytes),
		Physical: physical, Effective: cap,
	}
	if source == placement.SourceWorkerBudget {
		p.BrokerCapacity = &cap
	}
	return p, nil
}

func scaledCapacity(physical int64, ratio float64) int64 {
	total := float64(physical) * ratio
	if total >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(total)
}

func (p *localCapacityPolicy) scale() {
	p.Effective = placement.Resources{
		VCPUs:        scaledCapacity(p.Physical.VCPUs, p.CPU),
		MemoryMiB:    scaledCapacity(p.Physical.MemoryMiB, p.Memory),
		StorageBytes: scaledCapacity(p.Physical.StorageBytes, p.Storage),
	}
	p.Effective = p.brokerLimited(p.Effective)
}

func (p localCapacityPolicy) brokerLimited(cap placement.Resources) placement.Resources {
	if b := p.BrokerCapacity; b != nil {
		cap.VCPUs = min(cap.VCPUs, b.VCPUs)
		cap.MemoryMiB = min(cap.MemoryMiB, b.MemoryMiB)
		cap.StorageBytes = min(cap.StorageBytes, b.StorageBytes)
	}
	return cap
}

func (s *Server) oversubscriptionRoutes() {
	const path = "/v1/system/oversubscription"
	s.route("GET "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("admin", ""); err != nil {
			return err
		}
		v, err := s.readSettings(r.Context(), s.DB.ReadDB())
		if err != nil {
			return err
		}
		policy, err := s.localCapacity(r.Context())
		editable := err == nil
		if saved := v.Oversubscription; saved != nil {
			if editable {
				policy.CPU, policy.Memory, policy.Storage = saved.CPU, saved.Memory, saved.Storage
				policy.Effective = policy.brokerLimited(saved.Effective)
			} else {
				policy = *saved
			}
		} else if err != nil {
			return err
		}
		return write(w, 200, capacityView{policy, editable, v.Revision})
	})
	s.route("PATCH "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("admin", ""); err != nil {
			return err
		}
		var patch map[string]float64
		if err := decode(r, &patch); err != nil {
			return err
		}
		if len(patch) == 0 {
			return registry.ErrInvalid
		}
		for k, n := range patch {
			if (k != "cpu_ratio" && k != "memory_ratio" && k != "storage_ratio") || n < 1 || n > 16 {
				return fmt.Errorf("%w: CPU, memory and storage ratios must be between 1 and 16", registry.ErrInvalid)
			}
		}
		rev, err := revision(r)
		if err != nil {
			return err
		}
		policy, budgetErr := s.localCapacity(r.Context())
		return s.mutate(w, r, p, patch, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if budgetErr != nil {
				return registry.MutationResult{}, budgetErr
			}
			v, err := s.readSettings(ctx, tx)
			if err != nil {
				return registry.MutationResult{}, err
			}
			if v.Revision != rev {
				return registry.MutationResult{}, registry.ErrRevision
			}
			if prior := v.Oversubscription; prior != nil {
				policy.CPU, policy.Memory, policy.Storage = prior.CPU, prior.Memory, prior.Storage
			}
			for k, n := range patch {
				switch k {
				case "cpu_ratio":
					policy.CPU = n
				case "memory_ratio":
					policy.Memory = n
				case "storage_ratio":
					policy.Storage = n
				}
			}
			policy.scale()
			v.Oversubscription = &policy
			v.Revision++
			if _, err := tx.ExecContext(ctx, "UPDATE meta SET settings_json=? WHERE id=1", string(lifecycle.JSON(v))); err != nil {
				return registry.MutationResult{}, err
			}
			result := capacityView{policy, true, v.Revision}
			return registry.MutationResult{Response: lifecycle.JSON(result)}, registry.AppendEvent(ctx, tx, "maintenance", "", "", result, true)
		})
	})
}
