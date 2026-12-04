package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"sandbox-platform/internal/machinespec"
	rt "sandbox-platform/internal/runtime"
)

type MachineSpec struct {
	MachineID     string            `json:"machine_id"`
	Created       *machinespec.Spec `json:"created"`
	Current       machinespec.Spec  `json:"current"`
	Revision      int64             `json:"revision"`
	Hash          string            `json:"hash"`
	AdoptedAt     *time.Time        `json:"adopted_at,omitempty"`
	DeleteAt      *time.Time        `json:"delete_at,omitempty"`
	ExpiryFailure *string           `json:"expiry_error,omitempty"`
}

type MachineSpecCAS struct {
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
	ExpectedHash     string `json:"expected_hash,omitempty"`
}

func (c MachineSpecCAS) Supplied() bool { return c.ExpectedRevision != nil || c.ExpectedHash != "" }

func (c MachineSpecCAS) Check(current MachineSpec) error {
	if (c.ExpectedRevision != nil && *c.ExpectedRevision != current.Revision) ||
		(c.ExpectedHash != "" && c.ExpectedHash != current.Hash) {
		return ErrRevision
	}
	return nil
}

func readMachineSpec(ctx context.Context, q queryer, machine string) (MachineSpec, error) {
	var result MachineSpec
	result.MachineID = machine
	var created sql.NullString
	var current string
	var adopted, deleteAt sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT s.created_json,s.current_json,s.revision,s.hash,s.adopted_at,s.delete_at,s.expiry_failure
		FROM machine_specs s JOIN machines m ON m.id=s.machine_id
		WHERE s.machine_id=? AND m.deleted_at IS NULL`, machine).Scan(&created, &current, &result.Revision, &result.Hash, &adopted, &deleteAt, &result.ExpiryFailure)
	if errors.Is(err, sql.ErrNoRows) {
		return legacyMachineSpec(ctx, q, machine)
	}
	if err != nil {
		return MachineSpec{}, err
	}
	result.Current, err = machinespec.Decode([]byte(current))
	if err != nil {
		return MachineSpec{}, err
	}
	if created.Valid {
		original, err := machinespec.Decode([]byte(created.String))
		if err != nil {
			return MachineSpec{}, err
		}
		result.Created = &original
	}
	if adopted.Valid {
		when := time.UnixMilli(adopted.Int64).UTC()
		result.AdoptedAt = &when
	}
	if deleteAt.Valid {
		when := time.UnixMilli(deleteAt.Int64).UTC()
		result.DeleteAt = &when
	}
	return result, nil
}

func legacyMachineSpec(ctx context.Context, q queryer, machine string) (MachineSpec, error) {
	var launch string
	var base string
	if err := q.QueryRowContext(ctx, `SELECT template_id,spec_json FROM machines WHERE id=? AND deleted_at IS NULL`, machine).Scan(&base, &launch); err != nil {
		return MachineSpec{}, notFound(err)
	}
	var value struct {
		Size              *machinespec.Size `json:"resources"`
		LiveComputeGrowth *bool             `json:"live_compute_growth"`
		MemoryForkProfile string            `json:"memory_fork_profile"`
	}
	if err := json.Unmarshal([]byte(launch), &value); err != nil {
		return MachineSpec{}, err
	}
	if value.Size != nil && *value.Size == (machinespec.Size{}) {
		value.Size = nil
	}
	network, err := readMachineNetworkPolicy(ctx, q, machine)
	if err != nil {
		return MachineSpec{}, err
	}
	spec := machinespec.Spec{Version: machinespec.Version, Base: base, Size: value.Size, Networks: network.Networks,
		LiveComputeGrowth: value.LiveComputeGrowth, MemoryForkProfile: value.MemoryForkProfile}
	return MachineSpec{MachineID: machine, Current: spec, Hash: spec.Hash()}, nil
}

func (s *Store) GetMachineSpec(ctx context.Context, id string) (MachineSpec, error) {
	var value MachineSpec
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		value, err = readMachineSpec(ctx, tx, id)
		return err
	})
	return value, err
}

func (s *Store) GetMachineSpecTx(ctx context.Context, tx *sql.Tx, id string) (MachineSpec, error) {
	return readMachineSpec(ctx, tx, id)
}

type MachineSpecMetadata struct {
	Labels   map[string]string
	DeleteAt *time.Time
}

func machineSpecSchemaAvailable(ctx context.Context, q queryer) (bool, error) {
	var available bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM sqlite_schema WHERE type='table' AND name='machine_specs'
	)`).Scan(&available)
	return available, err
}

func (s *Store) MachineSpecListMetadata(ctx context.Context) (map[string]MachineSpecMetadata, error) {
	out := map[string]MachineSpecMetadata{}
	rows, err := s.reader.QueryContext(ctx, `SELECT machine_id,COALESCE(json_extract(current_json,'$.labels'),'{}'),delete_at
		FROM machine_specs WHERE json_type(current_json,'$.labels')='object' OR delete_at IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		var expiry sql.NullInt64
		if err := rows.Scan(&id, &raw, &expiry); err != nil {
			return nil, err
		}
		var value MachineSpecMetadata
		if err := json.Unmarshal([]byte(raw), &value.Labels); err != nil {
			return nil, err
		}
		if expiry.Valid {
			at := time.UnixMilli(expiry.Int64).UTC()
			value.DeleteAt = &at
		}
		out[id] = value
	}
	return out, rows.Err()
}

func (s *Store) SyncMachineSpecNetworksTx(ctx context.Context, tx *sql.Tx, machine string, networks []string) error {
	available, err := machineSpecSchemaAvailable(ctx, tx)
	if err != nil || !available {
		return err
	}
	current, err := readMachineSpec(ctx, tx, machine)
	if err != nil || current.Revision == 0 || slices.Equal(current.Current.Networks, networks) {
		return err
	}
	next := current.Current
	next.Networks = networks
	_, err = s.WriteMachineSpecTx(ctx, tx, current, next, time.Now(), false, nil, "", "")
	return err
}

func specExpiry(spec machinespec.Spec, now time.Time) (any, error) {
	if spec.DeleteAfter == nil {
		return nil, nil
	}
	when, err := spec.DeleteAfter.Deadline(now)
	if err != nil || when.IsZero() {
		return nil, err
	}
	return when.UnixMilli(), nil
}

// WriteMachineSpecTx commits the desired revision and its pending Runtime work
// together. The old launch record is maintained separately by its own mutators.
func (s *Store) WriteMachineSpecTx(ctx context.Context, tx *sql.Tx, current MachineSpec, next machinespec.Spec, now time.Time,
	resetExpiry bool, configure json.RawMessage, principal, credential string) (MachineSpec, error) {
	encoded, err := json.Marshal(next)
	if err != nil {
		return MachineSpec{}, err
	}
	var expiry any
	switch {
	case resetExpiry:
		expiry, err = specExpiry(next, now)
		if err != nil {
			return MachineSpec{}, err
		}
	case current.DeleteAt != nil:
		expiry = current.DeleteAt.UnixMilli()
	}
	nextHash := next.Hash()
	if nextHash == current.Hash && !resetExpiry {
		return current, nil
	}
	var affected sql.Result
	if current.Revision == 0 {
		affected, err = tx.ExecContext(ctx, `INSERT INTO machine_specs
			(machine_id,current_json,revision,hash,adopted_at,delete_at,package_principal_id,package_credential_id)
			VALUES(?,?,1,?,?,?,?,?)`, current.MachineID, string(encoded), nextHash, now.UnixMilli(), expiry, nullable(principal), nullable(credential))
	} else {
		var packagePrincipal, packageCredential any
		if !slices.Equal(current.Current.Packages, next.Packages) {
			packagePrincipal, packageCredential = nullable(principal), nullable(credential)
		}
		affected, err = tx.ExecContext(ctx, `UPDATE machine_specs SET current_json=?,revision=revision+1,hash=?,delete_at=?,
			expiry_failure=CASE WHEN ? THEN NULL ELSE expiry_failure END,
			package_principal_id=COALESCE(?,package_principal_id),package_credential_id=COALESCE(?,package_credential_id)
			WHERE machine_id=? AND revision=? AND hash=?`,
			string(encoded), nextHash, expiry, resetExpiry, packagePrincipal, packageCredential,
			current.MachineID, current.Revision, current.Hash)
	}
	if err != nil {
		return MachineSpec{}, err
	}
	if count, err := affected.RowsAffected(); err != nil || count != 1 {
		return MachineSpec{}, errors.Join(ErrRevision, err)
	}
	if !slices.Equal(current.Current.Packages, next.Packages) {
		if err := replaceMachineSpecPackages(ctx, tx, current.MachineID, next.Packages); err != nil {
			return MachineSpec{}, err
		}
	}
	if len(configure) != 0 {
		_, err := tx.ExecContext(ctx, `INSERT INTO machine_spec_applications(machine_id,revision,configure_json)
			VALUES(?,?,?) ON CONFLICT(machine_id) DO UPDATE SET
			revision=excluded.revision,configure_json=excluded.configure_json,operation_id=NULL`,
			current.MachineID, current.Revision+1, string(configure))
		if err != nil {
			return MachineSpec{}, err
		}
	}
	if err := AppendEvent(ctx, tx, "machine", current.MachineID, "", map[string]any{"action": "spec", "spec_revision": current.Revision + 1}, false); err != nil {
		return MachineSpec{}, err
	}
	return readMachineSpec(ctx, tx, current.MachineID)
}

type MachineSpecCapture struct {
	Spec      machinespec.Spec     `json:"spec"`
	Completed []MachineSpecPackage `json:"completed_packages,omitempty"`
	Running   *MachineSpecPackage  `json:"running_package,omitempty"`
	SourceID  string               `json:"source_machine_id,omitempty"`
}

// SeedMachineSpec records immutable creation and starts the child's expiration
// clock at its own acceptance. Live Fork never redispatches package commands.
func SeedMachineSpec(ctx context.Context, tx *sql.Tx, machine, parent, name, kind string,
	request, captured json.RawMessage, now time.Time, principal, credential string) error {
	var input struct {
		Spec        *machinespec.Spec        `json:"spec"`
		Labels      map[string]string        `json:"labels"`
		Isolated    *bool                    `json:"isolated"`
		DeleteAfter *machinespec.DeleteAfter `json:"delete_after"`
		Children    []struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		} `json:"children"`
	}
	if err := json.Unmarshal(request, &input); err != nil {
		return err
	}
	for _, child := range input.Children {
		if child.Name == name {
			input.Labels = child.Labels
			break
		}
	}
	var spec *machinespec.Spec
	var completed []MachineSpecPackage
	var running *MachineSpecPackage
	var sourceID string
	if len(captured) != 0 {
		var raw struct {
			Product *MachineSpecCapture `json:"product_spec_capture"`
		}
		if err := json.Unmarshal(captured, &raw); err != nil {
			return err
		}
		if raw.Product != nil {
			if err := raw.Product.Validate(); err != nil {
				return errors.Join(ErrInvalid, err)
			}
			spec, completed = &raw.Product.Spec, raw.Product.Completed
			running, sourceID = raw.Product.Running, raw.Product.SourceID
		}
	}
	if spec == nil && parent != "" && !oneOf(kind, "restore", rt.VMRestore) {
		inherited, err := readMachineSpec(ctx, tx, parent)
		if err != nil {
			return err
		}
		if inherited.Revision > 0 || len(inherited.Current.Networks) != 0 {
			spec = &inherited.Current
			completed, err = capturedSpecPackages(ctx, tx, parent)
			if err != nil {
				return err
			}
		}
	}
	if kind == "create" && input.Spec != nil {
		spec = input.Spec
		var size machinespec.Size
		if err := tx.QueryRowContext(ctx, `SELECT json_extract(spec_json,'$.resources.cpu_count'),
			json_extract(spec_json,'$.resources.memory_mib'),COALESCE(json_extract(spec_json,'$.resources.storage_gib'),0),
			COALESCE(json_extract(spec_json,'$.resources.overlay_gib'),0) FROM machines WHERE id=?`, machine).
			Scan(&size.CPUs, &size.Memory, &size.Storage, &size.Overlay); err != nil {
			return err
		}
		spec.Size = &size
		if spec.MemoryForkProfile == "" {
			// Placement and warm-pool admission have resolved the launch profile.
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(json_extract(spec_json,'$.memory_fork_profile'),'')
				FROM machines WHERE id=?`, machine).Scan(&spec.MemoryForkProfile); err != nil {
				return err
			}
		}
	}
	if spec == nil && (len(input.Labels) != 0 || input.Isolated != nil || input.DeleteAfter != nil) {
		legacy, err := legacyMachineSpec(ctx, tx, machine)
		if err != nil {
			return err
		}
		spec = &legacy.Current
	}
	if spec == nil {
		return nil
	}
	if oneOf(kind, "restore", rt.VMRestore) {
		spec.DeleteAfter = nil
	} else if input.DeleteAfter != nil {
		spec.DeleteAfter = input.DeleteAfter
	}
	if kind != "create" {
		// A derivative needs its own authorization before it gets personal accounts.
		spec.Agents, spec.Connections = nil, nil
	}
	// A derived machine can opt into isolation. An isolated source or
	// snapshot keeps that guarantee on every derivative.
	if input.Isolated != nil && (spec.Isolated == nil || !*spec.Isolated) {
		spec.Isolated = input.Isolated
	}
	if len(input.Labels) != 0 {
		labels := make(map[string]string, len(spec.Labels)+len(input.Labels))
		maps.Copy(labels, spec.Labels)
		maps.Copy(labels, input.Labels)
		spec.Labels = labels
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	value, err := machinespec.Decode(encoded)
	if err != nil {
		return errors.Join(ErrInvalid, err)
	}
	encoded, err = json.Marshal(value)
	if err != nil {
		return err
	}
	expiry, err := specExpiry(value, now)
	if err != nil {
		return errors.Join(ErrInvalid, err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO machine_specs
		(machine_id,created_json,current_json,revision,hash,delete_at,package_principal_id,package_credential_id)
		VALUES(?,?,?,1,?,?,?,?)`, machine, string(encoded), string(encoded), value.Hash(), expiry, nullable(principal), nullable(credential))
	if err != nil {
		return err
	}
	if err := replaceMachineSpecPackages(ctx, tx, machine, value.Packages); err != nil {
		return err
	}
	if err := restoreCompletedSpecPackages(ctx, tx, machine, completed); err != nil {
		return err
	}
	if kind == rt.VMRestore && running != nil {
		evidence := mustSpecJSON(map[string]string{"origin_machine_id": sourceID, "origin_task_id": running.TaskID})
		_, err := tx.ExecContext(ctx, `UPDATE machine_spec_packages SET state='running',attempts=?,task_id=?,execution_json=?,
			error='waiting_for_snapshot_task_adoption' WHERE machine_id=? AND command=? AND selected=1 AND state='pending'`,
			running.Attempts, running.TaskID, evidence, machine, running.Command)
		if err != nil {
			return err
		}
	}
	if oneOf(kind, "fork", "branch") || rt.IsNativeFork(kind) {
		_, err = tx.ExecContext(ctx, `UPDATE machine_spec_packages SET state='skipped',error='inherited_live_execution'
			WHERE machine_id=? AND state='pending'`, machine)
		if err != nil {
			return err
		}
	}
	if len(value.Networks) != 0 || value.Isolated != nil && *value.Isolated {
		networks := value.Networks
		if networks == nil {
			networks = []string{}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO machine_network_memberships(machine_id,policy_revision,networks_json,applied_revision)
			VALUES(?,2,?,1) ON CONFLICT(machine_id) DO UPDATE SET networks_json=excluded.networks_json`, machine, mustSpecJSON(networks))
	}
	return err
}

func mustSpecJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func (s *Store) CaptureMachineSpec(ctx context.Context, machine string) (*MachineSpecCapture, error) {
	return s.captureMachineSpec(ctx, machine, false)
}

func (s *Store) captureMachineSpec(ctx context.Context, machine string, includeRunning bool) (*MachineSpecCapture, error) {
	var out *MachineSpecCapture
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		available, err := machineSpecSchemaAvailable(ctx, tx)
		if err != nil || !available {
			return err
		}
		value, err := readMachineSpec(ctx, tx, machine)
		if err != nil || value.Revision == 0 {
			return err
		}
		captured := MachineSpecCapture{Spec: value.Current}
		captured.Completed, err = capturedSpecPackages(ctx, tx, machine)
		if err != nil {
			return err
		}
		if includeRunning {
			running, err := capturedRunningSpecPackage(ctx, tx, machine)
			if err != nil {
				return err
			}
			if running != nil {
				switch running.State {
				case "done":
					captured.Completed = append(captured.Completed, *running)
				case "running":
					captured.Running, captured.SourceID = running, machine
				}
			}
		}
		out = &captured
		return nil
	})
	return out, err
}

func (c MachineSpecCapture) Validate() error {
	raw, err := json.Marshal(c.Spec)
	if err != nil {
		return err
	}
	if _, err := machinespec.Decode(raw); err != nil {
		return err
	}
	if len(c.Completed) > 256 {
		return ErrInvalid
	}
	if c.Running != nil && (c.SourceID == "" || c.Running.State != "running" ||
		c.Running.Attempts < 0 || !slices.Contains(c.Spec.Packages, c.Running.Command)) {
		return ErrInvalid
	}
	if c.Running == nil && c.SourceID != "" {
		return ErrInvalid
	}
	for _, item := range c.Completed {
		if item.State != "done" || item.Index < 0 || item.Attempts < 0 || item.Command == "" || len(item.Command) > 8192 {
			return ErrInvalid
		}
	}
	return nil
}

func (s *Store) WithMachineSpecCapture(ctx context.Context, machine string, launch json.RawMessage) (json.RawMessage, error) {
	captured, err := s.captureMachineSpec(ctx, machine, true)
	if err != nil {
		return nil, err
	}
	policy, err := s.DefaultHTTPSPolicy(ctx, machine)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(launch, &raw); err != nil {
		return nil, err
	}
	if captured != nil {
		data, err := json.Marshal(captured)
		if err != nil {
			return nil, err
		}
		raw["product_spec_capture"] = data
	}
	data, err := json.Marshal(policy)
	if err != nil {
		return nil, err
	}
	raw["default_https_policy"] = data
	return json.Marshal(raw)
}
