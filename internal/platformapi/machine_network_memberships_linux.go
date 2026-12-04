package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

func (s *Server) registerMachineNetworkPolicyRoutes() {
	s.route("GET /v1/machines/{machine}/networks", s.getMachineNetworkPolicy)
	s.route("PUT /v1/machines/{machine}/networks", s.putMachineNetworkPolicy)
}

func networkPolicyResponse(w http.ResponseWriter, result registry.MachineNetworkPolicy) error {
	w.Header().Set("ETag", strconv.Quote(strconv.FormatInt(result.PolicyRevision, 10)))
	return write(w, http.StatusOK, result)
}

func (s *Server) getMachineNetworkPolicy(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	policy, err := s.DB.MachineNetworkPolicy(r.Context(), machine)
	if err != nil {
		return err
	}
	return networkPolicyResponse(w, policy)
}

func (s *Server) putMachineNetworkPolicy(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.AuthorizeOrganizationAdmin(); err != nil {
		return err
	}
	if err := p.Authorize(auth.ActionRead, r.PathValue("machine")); err != nil {
		return err
	}
	expected, err := revision(r)
	if err != nil {
		return err
	}
	var input struct {
		Networks *[]string `json:"networks"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	if input.Networks == nil {
		return registry.ErrInvalid
	}
	networks, err := registry.CanonicalMachineNetworks(*input.Networks)
	if err != nil {
		return err
	}
	ctx, id := r.Context(), r.PathValue("machine")
	machine, err := s.DB.GetMachine(ctx, id)
	if err != nil {
		return err
	}
	if machine.DeletedAt != nil || machine.CurrentBinding == nil {
		return registry.ErrNotFound
	}
	binding := *machine.CurrentBinding
	adapter, err := s.ForBinding(binding)
	if err != nil {
		return err
	}
	worker := workerclient.MembershipForAdapter(adapter, binding.RuntimeBundleID)
	if worker == nil || binding.RuntimeInstanceObjectID == "" {
		return &rt.CapabilityError{Capability: "machine_network_memberships", Status: rt.Capability{
			Status: "unsupported", ReasonCode: "MANAGED_WORKER_REQUIRED",
			Message: "machine Networks require an assigned managed Worker execution",
		}}
	}
	raw, err := s.applyMutation(r, p, networks, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if _, err := auth.OrganizationAdminTx(ctx, tx, p); err != nil {
			return registry.MutationResult{}, err
		}
		result, err := s.DB.ReplaceMachineNetworkPolicyTx(ctx, tx, id, binding.ID, expected, networks)
		if err == nil {
			err = s.DB.SyncMachineSpecNetworksTx(ctx, tx, id, result.Networks)
		}
		if err == nil {
			err = registry.AppendEvent(ctx, tx, "machine", id, "", map[string]any{"action": "network_policy", "policy_revision": result.PolicyRevision}, false)
		}
		return registry.MutationResult{Response: lifecycle.JSON(result)}, err
	})
	if err != nil {
		return err
	}
	var original registry.MachineNetworkPolicy
	if err := json.Unmarshal(raw, &original); err != nil {
		return err
	}
	current, err := s.DB.MachineNetworkPolicy(ctx, id)
	if err != nil {
		return err
	}
	if current.PolicyRevision != original.PolicyRevision {
		original.Status = "superseded"
		return networkPolicyResponse(w, original)
	}
	if current.Status == "applied" {
		return networkPolicyResponse(w, current)
	}
	_, err = worker.ApplyMachineNetworkMembership(ctx, workerclient.NetworkMembershipRequest{
		Expected:   lifecycle.WorkerExecution(binding),
		Membership: *current.RuntimePolicy(),
	})
	if err != nil {
		var fault *workerclient.Fault
		if errors.As(err, &fault) {
			return &lifecycle.Failure{Code: fault.Code, Message: fault.Message}
		}
		return err
	}
	if err := s.DB.RecordMachineNetworkPolicy(ctx, binding, current.PolicyRevision); err != nil {
		return err
	}
	current, err = s.DB.MachineNetworkPolicy(ctx, id)
	if err != nil {
		return err
	}
	return networkPolicyResponse(w, current)
}
