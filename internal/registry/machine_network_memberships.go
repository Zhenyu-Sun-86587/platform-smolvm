package registry

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"sandbox-platform/internal/networklabels"
	rt "sandbox-platform/internal/runtime"
)

// CanonicalMachineNetworks is shared by the machine Networks and Spec inputs.
func CanonicalMachineNetworks(input []string) ([]string, error) {
	networks, err := networklabels.Canonical(input)
	if err != nil {
		return nil, ErrInvalid
	}
	return networks, nil
}

// MachineNetworkPolicy is a replacement set and its durable Worker receipt.
// Revision one is the implicit default pool for pre-M11 machines.
type MachineNetworkPolicy struct {
	organizationID  string
	MachineID       string   `json:"machine_id"`
	Networks        []string `json:"networks"`
	Isolated        bool     `json:"isolated"`
	PolicyRevision  int64    `json:"policy_revision"`
	AppliedRevision int64    `json:"applied_revision"`
	Status          string   `json:"status"`
}

func (p MachineNetworkPolicy) RuntimePolicy() *rt.NetworkPolicy {
	if p.PolicyRevision == 1 {
		return nil
	}
	networks := p.Networks
	if p.organizationID != "" {
		if len(networks) == 0 && !p.Isolated {
			networks = []string{""}
		}
		encoded := make([]string, 0, len(networks))
		for _, name := range networks {
			digest := sha256.Sum256([]byte(p.organizationID + "\x00" + name))
			encoded = append(encoded, "org-"+hex.EncodeToString(digest[:24]))
		}
		slices.Sort(encoded)
		networks = encoded
	}
	return &rt.NetworkPolicy{PolicyRevision: p.PolicyRevision, Networks: networks, Isolated: p.Isolated}
}

func readMachineNetworkPolicy(ctx context.Context, q queryer, machine string) (MachineNetworkPolicy, error) {
	policy := MachineNetworkPolicy{MachineID: machine}
	var raw string
	var current bool
	err := q.QueryRowContext(ctx, `SELECT COALESCE(n.networks_json,'[]'),COALESCE(n.policy_revision,1),
		COALESCE(n.applied_revision,1),COALESCE(n.applied_binding_id=m.current_binding_id,0),
		COALESCE(json_extract(spec.current_json,'$.isolated'),0),coalesce(o.organization_id,'')
		FROM machines m LEFT JOIN machine_network_memberships n ON n.machine_id=m.id
		LEFT JOIN machine_specs spec ON spec.machine_id=m.id
  LEFT JOIN machine_ownership o ON o.machine_id=m.id
		WHERE m.id=? AND m.deleted_at IS NULL`, machine).Scan(&raw, &policy.PolicyRevision, &policy.AppliedRevision, &current, &policy.Isolated, &policy.organizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return MachineNetworkPolicy{}, ErrNotFound
	}
	if err != nil {
		return MachineNetworkPolicy{}, err
	}
	if err := json.Unmarshal([]byte(raw), &policy.Networks); err != nil {
		return MachineNetworkPolicy{}, err
	}
	policy.Status = "pending"
	if policy.PolicyRevision == 1 || (current && policy.AppliedRevision == policy.PolicyRevision) {
		policy.Status = "applied"
	}
	return policy, nil
}

func (s *Store) MachineNetworkPolicy(ctx context.Context, machine string) (MachineNetworkPolicy, error) {
	return readMachineNetworkPolicy(ctx, s.reader, machine)
}

func (s *Store) ReplaceMachineNetworkPolicyTx(ctx context.Context, tx *sql.Tx, machine, binding string, expected int64, input []string) (MachineNetworkPolicy, error) {
	networks, err := CanonicalMachineNetworks(input)
	if err != nil {
		return MachineNetworkPolicy{}, err
	}
	current, err := readMachineNetworkPolicy(ctx, tx, machine)
	if err != nil {
		return MachineNetworkPolicy{}, err
	}
	if current.PolicyRevision != expected {
		return MachineNetworkPolicy{}, ErrRevision
	}
	if slices.Equal(current.Networks, networks) {
		return current, nil
	}
	var valid, busy bool
	if err := tx.QueryRowContext(ctx, `SELECT current_binding_id=?,
		EXISTS(SELECT 1 FROM operations WHERE machine_id=machines.id AND state NOT IN ('succeeded','failed','cancelled'))
		FROM machines WHERE id=? AND deleted_at IS NULL`, binding, machine).Scan(&valid, &busy); err != nil {
		return MachineNetworkPolicy{}, err
	}
	if !valid || busy {
		return MachineNetworkPolicy{}, ErrConflict
	}
	raw, err := json.Marshal(networks)
	if err != nil {
		return MachineNetworkPolicy{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO machine_network_memberships(machine_id,policy_revision,networks_json,applied_revision)
		VALUES(?,?,?,1) ON CONFLICT(machine_id) DO UPDATE SET
		policy_revision=excluded.policy_revision,networks_json=excluded.networks_json`, machine, expected+1, string(raw))
	if err != nil {
		return MachineNetworkPolicy{}, err
	}
	return readMachineNetworkPolicy(ctx, tx, machine)
}

// RecordMachineNetworkPolicy records only the matching desired revision and
// current binding. A retry after a new policy or owner can never mark it applied.
func (s *Store) RecordMachineNetworkPolicy(ctx context.Context, binding Binding, policyRevision int64) error {
	result, err := s.writer.ExecContext(ctx, `UPDATE machine_network_memberships
		SET applied_revision=?,applied_binding_id=?
		WHERE machine_id=? AND policy_revision=? AND EXISTS(SELECT 1 FROM machines m
			JOIN runtime_bindings b ON b.id=m.current_binding_id
			WHERE m.id=machine_network_memberships.machine_id AND m.deleted_at IS NULL
			AND b.id=? AND b.generation=? AND COALESCE(b.execution_epoch,0)=? AND COALESCE(b.incarnation_id,'')=?)`,
		policyRevision, binding.ID, binding.MachineID, policyRevision,
		binding.ID, binding.Generation, binding.ExecutionEpoch, binding.IncarnationID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrStaleObservation
	}
	return nil
}

func recordInitialMachineNetworkPolicy(ctx context.Context, tx *sql.Tx, binding Binding, policy rt.NetworkPolicy) error {
	current, err := readMachineNetworkPolicy(ctx, tx, binding.MachineID)
	if err != nil {
		return err
	}
	expected := current.RuntimePolicy()
	if expected == nil || policy.PolicyRevision != expected.PolicyRevision || policy.Isolated != expected.Isolated || !slices.Equal(policy.Networks, expected.Networks) {
		return ErrStaleObservation
	}
	result, err := tx.ExecContext(ctx, `UPDATE machine_network_memberships SET applied_revision=policy_revision,applied_binding_id=?
		WHERE machine_id=? AND policy_revision=?`, binding.ID, binding.MachineID, policy.PolicyRevision)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed != 1 {
		return ErrStaleObservation
	}
	return nil
}

// matchingMachineNetworkMembership is used by M01's shared admission and
// dispatch predicate with the existing source m and target aliases in scope.
const matchingMachineNetworkMembership = `
	EXISTS (SELECT 1 FROM (SELECT 1)
		LEFT JOIN machine_network_memberships source_networks ON source_networks.machine_id=m.id
		LEFT JOIN machine_network_memberships target_networks ON target_networks.machine_id=target.id
		LEFT JOIN machine_specs source_spec ON source_spec.machine_id=m.id
		LEFT JOIN machine_specs target_spec ON target_spec.machine_id=target.id
		LEFT JOIN machine_ownership source_owner ON source_owner.machine_id=m.id
		LEFT JOIN machine_ownership target_owner ON target_owner.machine_id=target.id
		WHERE coalesce(source_owner.organization_id,'')=coalesce(target_owner.organization_id,'') AND (source_networks.machine_id IS NULL OR (
			source_networks.policy_revision=source_networks.applied_revision
			AND source_networks.applied_binding_id=m.current_binding_id))
		AND (target_networks.machine_id IS NULL OR (
			target_networks.policy_revision=target_networks.applied_revision
			AND target_networks.applied_binding_id=target.current_binding_id))
		AND (
			json_array_length(COALESCE(source_networks.networks_json,'[]'))=0
			AND json_array_length(COALESCE(target_networks.networks_json,'[]'))=0
			AND COALESCE(json_extract(source_spec.current_json,'$.isolated'),0)=0
			AND COALESCE(json_extract(target_spec.current_json,'$.isolated'),0)=0
			OR EXISTS (SELECT 1 FROM json_each(source_networks.networks_json) s
				JOIN json_each(target_networks.networks_json) t ON t.value=s.value)
		)
	)`
