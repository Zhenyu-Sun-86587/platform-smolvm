package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/machinespec"
	"sandbox-platform/internal/registry"
)

type machineSpecView struct {
	registry.MachineSpec
	Observed machineSpecObserved           `json:"observed"`
	Packages []registry.MachineSpecPackage `json:"packages"`
}

type machineSpecInput struct {
	registry.MachineSpecCAS
	Patch json.RawMessage `json:"patch"`
}

type machineSpecChange struct {
	Path   string          `json:"path"`
	Before json.RawMessage `json:"before,omitempty"`
	After  json.RawMessage `json:"after,omitempty"`
	Effect string          `json:"effect"`
	Reason string          `json:"reason"`
}

type machineSpecPlan struct {
	MachineID  string              `json:"machine_id"`
	Revision   int64               `json:"revision"`
	Hash       string              `json:"hash"`
	Next       machinespec.Spec    `json:"next"`
	Changes    []machineSpecChange `json:"changes"`
	Applicable bool                `json:"applicable"`

	configure      patchMachine
	environment    *environment.Configuration
	explicitExpiry bool
	waitForRunning bool
}

type machineSpecResult struct {
	Status    string              `json:"status"`
	Plan      machineSpecPlan     `json:"plan"`
	Spec      machineSpecView     `json:"spec"`
	Operation *registry.Operation `json:"operation,omitempty"`
}

func machineSpecError(err error) error {
	if errors.Is(err, machinespec.ErrInvalid) {
		return fmt.Errorf("%w: %s", registry.ErrInvalid, err)
	}
	return environmentError(err)
}

func (s *Server) registerMachineSpecRoutes() {
	s.route("GET /v1/machines/{machine}/spec", s.getMachineSpec)
	s.route("POST /v1/machines/{machine}/spec/plan", s.planMachineSpec)
	s.route("PATCH /v1/machines/{machine}/spec", s.applyMachineSpec)
	s.route("GET /v1/machines/{machine}/labels", s.getMachineLabels)
	s.route("PATCH /v1/machines/{machine}/labels", s.patchMachineLabels)
	s.route("POST /v1/machines/{machine}/spec/packages/retry", s.retryMachineSpecPackage)
}

func (s *Server) machineSpecView(ctx context.Context, machine string) (machineSpecView, error) {
	value, err := s.DB.GetMachineSpec(ctx, machine)
	if err != nil {
		return machineSpecView{}, err
	}
	packages, err := s.DB.MachineSpecPackages(ctx, machine)
	if err != nil {
		return machineSpecView{}, err
	}
	observed, err := s.observeMachineSpec(ctx, machine)
	return machineSpecView{MachineSpec: value, Observed: observed, Packages: packages}, err
}

func (s *Server) getMachineSpec(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	value, err := s.machineSpecView(r.Context(), machine)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, value)
}

func (s *Server) specProposal(ctx context.Context, p auth.Principal, machine string, input machineSpecInput) (machineSpecPlan, registry.Machine, error) {
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return machineSpecPlan{}, registry.Machine{}, err
	}
	if !json.Valid(input.Patch) {
		return machineSpecPlan{}, registry.Machine{}, registry.ErrInvalid
	}
	current, err := s.DB.GetMachineSpec(ctx, machine)
	if err != nil {
		return machineSpecPlan{}, registry.Machine{}, err
	}
	m, err := s.DB.GetMachine(ctx, machine)
	if err != nil {
		return machineSpecPlan{}, registry.Machine{}, err
	}
	next, err := machinespec.Merge(current.Current, input.Patch)
	if err != nil {
		return machineSpecPlan{}, registry.Machine{}, machineSpecError(err)
	}
	plan, err := s.buildMachineSpecPlan(ctx, p, m, current, next, input.Patch)
	return plan, m, err
}

func (s *Server) planMachineSpec(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var input machineSpecInput
	if err := decode(r, &input); err != nil {
		return err
	}
	plan, _, err := s.specProposal(r.Context(), p, r.PathValue("machine"), input)
	if err != nil {
		return err
	}
	if err := input.MachineSpecCAS.Check(registry.MachineSpec{Revision: plan.Revision, Hash: plan.Hash}); err != nil {
		return err
	}
	return write(w, http.StatusOK, plan)
}

var errSpecRefused = errors.New("machine spec changes were refused")

func (s *Server) applyMachineSpec(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var input machineSpecInput
	if err := decode(r, &input); err != nil {
		return err
	}
	if !input.Supplied() {
		return fmt.Errorf("%w: expected_revision or expected_hash is required", registry.ErrInvalid)
	}
	machine := r.PathValue("machine")
	plan, m, err := s.specProposal(r.Context(), p, machine, input)
	if err != nil {
		return err
	}
	raw, err := s.applyMutation(r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		current, err := s.DB.GetMachineSpecTx(ctx, tx, machine)
		if err != nil {
			return registry.MutationResult{}, err
		}
		if err := input.MachineSpecCAS.Check(current); err != nil {
			return registry.MutationResult{}, err
		}
		if current.Revision != plan.Revision || current.Hash != plan.Hash {
			return registry.MutationResult{}, registry.ErrRevision
		}
		if !plan.Applicable {
			return registry.MutationResult{}, errSpecRefused
		}
		if err := s.DB.CheckMachineSpecWorkTx(ctx, tx, machine); err != nil {
			return registry.MutationResult{}, err
		}
		var machineRevision int64
		var busy bool
		err = tx.QueryRowContext(ctx, `SELECT revision,EXISTS(SELECT 1 FROM operation_locks WHERE machine_id=machines.id)
			FROM machines WHERE id=? AND deleted_at IS NULL`, machine).Scan(&machineRevision, &busy)
		if err != nil {
			return registry.MutationResult{}, err
		}
		if machineRevision != m.Revision || busy {
			return registry.MutationResult{}, registry.ErrConflict
		}
		if plan.environment != nil {
			env, err := s.environmentStore().Configure(ctx, tx, machine, plan.environment.Revision, *plan.environment)
			if err != nil {
				return registry.MutationResult{}, machineSpecError(err)
			}
			for _, binding := range env.Effective {
				if binding.Status == "missing" && plan.Next.Secrets[binding.Variable] != "" {
					return registry.MutationResult{}, machineSpecError(environment.ErrMissing)
				}
			}
		}
		if !slices.Equal(current.Current.Networks, plan.Next.Networks) {
			expected, err := s.DB.MachineNetworkPolicy(ctx, machine)
			if err != nil {
				return registry.MutationResult{}, err
			}
			if _, err := s.DB.ReplaceMachineNetworkPolicyTx(ctx, tx, machine, m.CurrentBinding.ID, expected.PolicyRevision, plan.Next.Networks); err != nil {
				return registry.MutationResult{}, err
			}
		}
		var config json.RawMessage
		if plan.configure.Resources != nil || plan.configure.Policy != nil {
			config = lifecycle.JSON(struct {
				patchMachine
				WaitForRunning bool `json:"machine_spec_wait_for_running,omitempty"`
			}{plan.configure, plan.waitForRunning})
		}
		value, err := s.DB.WriteMachineSpecTx(ctx, tx, current, plan.Next, time.Now(), plan.explicitExpiry, config, p.ID, p.CredentialID)
		if err != nil {
			return registry.MutationResult{}, machineSpecError(err)
		}
		return registry.MutationResult{Response: lifecycle.JSON(struct {
			Plan  machineSpecPlan      `json:"plan"`
			Value registry.MachineSpec `json:"value"`
		}{plan, value})}, nil
	})
	if errors.Is(err, errSpecRefused) {
		view, err := s.machineSpecView(r.Context(), machine)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, machineSpecResult{Status: "refused", Plan: plan, Spec: view})
	}
	if err != nil {
		return err
	}
	var receipt struct {
		Plan  machineSpecPlan      `json:"plan"`
		Value registry.MachineSpec `json:"value"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return err
	}
	view, err := s.machineSpecView(r.Context(), machine)
	if err != nil {
		return err
	}
	response := machineSpecResult{Status: "applied", Plan: receipt.Plan, Spec: view}
	if receipt.Value.Revision != view.Revision {
		response.Status = "superseded"
		return write(w, http.StatusOK, response)
	}
	for _, change := range receipt.Plan.Changes {
		switch change.Path {
		case "networks":
			if view.Observed.Networks.Status != "applied" {
				response.Status = "pending"
			}
		case "packages":
			if slices.ContainsFunc(view.Packages, func(item registry.MachineSpecPackage) bool { return item.Selected && item.State == "failed" }) {
				response.Status = "partial"
			} else if slices.ContainsFunc(view.Packages, func(item registry.MachineSpecPackage) bool {
				return item.Selected && (item.State == "pending" || item.State == "running")
			}) {
				response.Status = "pending"
			}
		}
		if change.Effect == "reboot" {
			response.Status = "pending"
		}
	}
	work, err := s.DB.MachineSpecWork(r.Context(), machine)
	if err != nil {
		return err
	}
	if work.Revision == view.Revision {
		if work.OperationID == "" {
			response.Status = "pending"
		} else {
			op, err := s.DB.GetOperation(r.Context(), work.OperationID)
			if err != nil {
				return err
			}
			response.Operation = &op
			switch {
			case op.State == registry.Failed || op.State == registry.Cancelled:
				response.Status = "partial"
			case op.State == registry.RecoveryRequired:
				response.Status = "unknown"
			case !op.Terminal():
				response.Status = "pending"
			case op.State == registry.Succeeded && response.Status == "pending":
				var result struct {
					Status string `json:"status"`
				}
				if json.Unmarshal(op.Result, &result) == nil && result.Status == "applied" &&
					!slices.ContainsFunc(receipt.Plan.Changes, func(change machineSpecChange) bool { return change.Path == "networks" || change.Path == "packages" }) {
					response.Status = "applied"
				}
			}
		}
	}
	return write(w, http.StatusOK, response)
}

type machineLabelsView struct {
	MachineID string            `json:"machine_id"`
	Labels    map[string]string `json:"labels"`
	Revision  int64             `json:"revision"`
	Hash      string            `json:"hash"`
}

func specLabels(value registry.MachineSpec) machineLabelsView {
	labels := value.Current.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	return machineLabelsView{value.MachineID, labels, value.Revision, value.Hash}
}

func (s *Server) getMachineLabels(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	id := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, id); err != nil {
		return err
	}
	value, err := s.DB.GetMachineSpec(r.Context(), id)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, specLabels(value))
}

func (s *Server) patchMachineLabels(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return err
	}
	var input struct {
		registry.MachineSpecCAS
		machinespec.LabelChange
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	if !input.Supplied() {
		return fmt.Errorf("%w: expected_revision or expected_hash is required", registry.ErrInvalid)
	}
	return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		current, err := s.DB.GetMachineSpecTx(ctx, tx, machine)
		if err != nil {
			return registry.MutationResult{}, err
		}
		if err := input.Check(current); err != nil {
			return registry.MutationResult{}, err
		}
		next := current.Current
		next.Labels, err = input.Apply(next.Labels)
		if err != nil {
			return registry.MutationResult{}, machineSpecError(err)
		}
		if !maps.Equal(current.Current.Labels, next.Labels) {
			current, err = s.DB.WriteMachineSpecTx(ctx, tx, current, next, time.Now(), false, nil, p.ID, p.CredentialID)
		}
		return registry.MutationResult{Response: lifecycle.JSON(specLabels(current))}, err
	})
}

func (s *Server) retryMachineSpecPackage(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return err
	}
	var input struct {
		Index *int `json:"index"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	if input.Index == nil || *input.Index < 0 {
		return registry.ErrInvalid
	}
	return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		err := s.DB.RetryMachineSpecPackageTx(ctx, tx, machine, *input.Index, p.ID, p.CredentialID)
		return registry.MutationResult{Response: lifecycle.JSON(map[string]string{"state": "pending"})}, err
	})
}
