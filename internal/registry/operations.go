package registry

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"sandbox-platform/internal/placement"
	rt "sandbox-platform/internal/runtime"
)

const operationColumns = `id, COALESCE(organization_id, ''), control_epoch, COALESCE(principal_id, ''), COALESCE(machine_id, ''),
	COALESCE(source_machine_id, ''), COALESCE(binding_id, ''), binding_generation, runtime_name,
	kind, state, stage, request_json, COALESCE(dispatch_json, ''), COALESCE(result_json, ''),
	COALESCE(error_json, ''), effect, created_at, updated_at, version, heavy, wake_pending,
	COALESCE(source_disposition, ''), source_lock_released, worker_id,
	COALESCE(runtime_instance_id,''), COALESCE(runtime_bundle_id,''),
	COALESCE((SELECT i.local_instance_id FROM runtime_instances i WHERE i.id=operations.runtime_instance_id),''),
	COALESCE((SELECT m.name FROM machines m WHERE m.id=operations.machine_id),'')`

func scanOperation(row scanner) (Operation, error) {
	var op Operation
	var request, dispatch, result, failure string
	var created, updated int64
	err := row.Scan(&op.ID, &op.OrganizationID, &op.ControlEpoch, &op.PrincipalID, &op.MachineID, &op.SourceMachineID, &op.BindingID,
		&op.BindingGeneration, &op.RuntimeName, &op.Kind, &op.State, &op.Stage, &request, &dispatch, &result, &failure,
		&op.Effect, &created, &updated, &op.Version, &op.Heavy, &op.WakePending, &op.SourceDisposition, &op.SourceLockReleased,
		&op.WorkerID, &op.RuntimeInstanceID, &op.RuntimeBundleID, &op.LocalInstanceID, &op.MachineName)
	op.Request = json.RawMessage(request)
	op.Dispatch = json.RawMessage(dispatch)
	if result != "" {
		op.Result = json.RawMessage(result)
	}
	if failure != "" {
		op.Error = json.RawMessage(failure)
	}
	op.CreatedAt = time.UnixMilli(created).UTC()
	op.UpdatedAt = time.UnixMilli(updated).UTC()
	return op, notFound(err)
}

func readOperation(ctx context.Context, q queryer, id string) (Operation, error) {
	return readSelectedOperation(ctx, q, "?", id)
}

func readSelectedOperation(ctx context.Context, q queryer, selector string, args ...any) (Operation, error) {
	op, err := scanOperation(q.QueryRowContext(ctx, "SELECT "+operationColumns+" FROM operations WHERE id=("+selector+")", args...))
	if err != nil {
		return op, err
	}
	return loadChildren(ctx, q, op)
}

func loadChildren(ctx context.Context, q queryer, op Operation) (Operation, error) {
	if !rt.IsNativeFork(op.Kind) {
		return op, nil
	}
	children, err := queryRows(ctx, q, `SELECT c.ordinal, b.machine_id, c.binding_id, c.state,
		COALESCE(c.resource_independence, ''), COALESCE(c.error_code, ''), c.resource_proof_json, c.attempt, b.worker_id, m.name
		FROM operation_children c JOIN runtime_bindings b ON b.id = c.binding_id JOIN machines m ON m.id = b.machine_id
		WHERE c.operation_id = ? ORDER BY c.ordinal`, func(row scanner) (OperationChild, error) {
		var child OperationChild
		var proof string
		if err := row.Scan(&child.Ordinal, &child.MachineID, &child.BindingID, &child.State, &child.ResourceIndependence, &child.ErrorCode, &proof, &child.Attempt, &child.WorkerID, &child.MachineName); err != nil {
			return child, err
		}
		return child, json.Unmarshal([]byte(proof), &child.ResourceProof)
	}, op.ID)
	if err != nil {
		return Operation{}, err
	}
	if len(children) > 0 {
		op.Children = children
	}
	return op, nil
}

func (s *Store) GetOperation(ctx context.Context, id string) (Operation, error) {
	return s.selectedOperation(ctx, "?", id)
}

func (s *Store) GetOperationTx(ctx context.Context, tx *sql.Tx, id string) (Operation, error) {
	return readOperation(ctx, tx, id)
}

func (s *Store) ListOperations(ctx context.Context, kind string, visible func(Operation) bool) ([]Operation, error) {
	var (
		all []Operation
		err error
	)
	if kind == "restore" {
		all, err = queryRows(ctx, s.reader, "SELECT "+operationColumns+
			" FROM operations WHERE kind IN (?,?,?) OR (kind=? AND json_extract(request_json,'$.action')='restore') ORDER BY created_at DESC,id",
			scanOperation, "restore", rt.VMRestore, rt.VMRollback, rt.DiskBackupOperation)
	} else {
		all, err = queryRows(ctx, s.reader, "SELECT "+operationColumns+" FROM operations WHERE (?='' OR kind=?) ORDER BY created_at DESC,id", scanOperation, kind, kind)
	}
	if err != nil {
		return nil, err
	}
	var items []Operation
	for _, op := range all {
		if visible(op) {
			value, err := loadChildren(ctx, s.reader, op)
			if err != nil {
				return nil, err
			}
			items = append(items, value)
		}
	}
	return items, nil
}

func (s *Store) ListPending(ctx context.Context) ([]Operation, error) {
	return queryRows(ctx, s.reader, "SELECT "+operationColumns+
		" FROM operations WHERE state IN ('queued','dispatching','observing','recovery_required') OR (wake_pending=1 AND state='succeeded') ORDER BY created_at,id",
		scanOperation)
}

func (s *Store) Accept(ctx context.Context, r AcceptRequest) (Operation, bool, error) {
	envelope := r.mutation()
	if err := validateMutation(envelope); err != nil {
		return Operation{}, false, err
	}
	if r.RequireGuestSelfDeleteReceipt && (r.Kind != "delete" || r.AdmitGuest == nil || r.Scope != "POST "+GuestSelfDeletePath) {
		return Operation{}, false, ErrInvalid
	}
	if !validateLabel(r.Kind, 100) {
		return Operation{}, false, fmt.Errorf("%w: operation kind is required", ErrInvalid)
	}
	if r.WorkerID != "" && !validWorkerID(r.WorkerID) {
		return Operation{}, false, fmt.Errorf("%w: invalid Worker ID", ErrInvalid)
	}
	if err := validateForkChildren(r); err != nil {
		return Operation{}, false, err
	}
	creates := oneOf(r.Kind, "create", "fork", "branch", "clone", "restore", rt.VMRestore)
	if r.RuntimeInstanceID != "" && r.Kind != "create" && r.Kind != rt.VMRestore && (r.Kind != rt.VolumeOperation || r.MachineID != "") {
		return Operation{}, false, fmt.Errorf("%w: only a new machine can select a runtime instance", ErrInvalid)
	}
	fromSource := creates && r.Kind != "create" && r.MachineID != ""
	if r.ResolveMachine != nil && (creates || r.MachineID != "") {
		return Operation{}, false, fmt.Errorf("%w: machine resolver requires an existing object", ErrInvalid)
	}
	if creates && (!validateLabel(r.Name, 255) || r.Kind == "create" && r.MachineID != "" ||
		oneOf(r.Kind, "fork", "branch") && !fromSource) {
		return Operation{}, false, fmt.Errorf("%w: a new machine name and eligible source are required", ErrInvalid)
	}

	r.Locks = slices.Clone(r.Locks)
	sort.Slice(r.Locks, func(i, j int) bool { return r.Locks[i].MachineID < r.Locks[j].MachineID })
	for i, lock := range r.Locks {
		if lock.MachineID == "" || lock.ExpectedGeneration < 0 || (i > 0 && lock.MachineID == r.Locks[i-1].MachineID) {
			return Operation{}, false, fmt.Errorf("%w: invalid or repeated operation lock target", ErrInvalid)
		}
	}
	request, err := ensureJSON(r.Request, "{}")
	if err != nil {
		return Operation{}, false, err
	}
	bindingSpec := request
	idle, err := ensureJSON(r.IdlePolicy, "{}")
	if err != nil {
		return Operation{}, false, err
	}
	idleCanonical, err := canonicalJSON([]byte(idle))
	if err != nil {
		return Operation{}, false, err
	}

	capacityOperation := creates || rt.IsNativeFork(r.Kind) || r.Kind == "configure"
	var observed *placement.LocalCapacity
	var observationErr error
	if capacityOperation && (r.WorkerID == "" || r.WorkerID == LocalWorkerID) && s.ObserveLocalCapacity != nil {
		var capacity placement.LocalCapacity
		capacity, observationErr = s.ObserveLocalCapacity(ctx)
		if observationErr == nil {
			observed = &capacity
		}
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return Operation{}, false, err
	}
	defer tx.Rollback()

	existing, found, err := readIdempotency(ctx, tx, envelope)
	if err != nil {
		return Operation{}, false, err
	}
	var replay Operation
	if found {
		if existing.OperationID == "" {
			return Operation{}, false, ErrIdempotency
		}
		replay, err = readOperation(ctx, tx, existing.OperationID)
		if err != nil {
			return Operation{}, false, err
		}
	}
	if r.ResolveMachine != nil {
		r.MachineID, err = r.ResolveMachine(ctx, tx, replay.MachineID)
		if err != nil {
			return Operation{}, false, err
		}
		if r.MachineID == "" {
			return Operation{}, false, ErrNotFound
		}
	}
	if r.CheckOrganizationMachine != nil {
		if r.MachineID != "" {
			if err := r.CheckOrganizationMachine(ctx, tx, r.MachineID); err != nil {
				return Operation{}, false, err
			}
		}
		for _, lock := range r.Locks {
			if err := r.CheckOrganizationMachine(ctx, tx, lock.MachineID); err != nil {
				return Operation{}, false, err
			}
		}
	}
	if r.OrganizationID != "" && r.AdmitGuest == nil && r.CheckOrganizationMachine != nil && !r.OrganizationKey {
		role, err := OrganizationRoleTx(ctx, tx, r.OrganizationID, r.PrincipalID)
		if err != nil {
			return Operation{}, false, err
		}
		if r.OwnerPrincipalID != "" && r.OwnerPrincipalID != r.PrincipalID {
			if r.Kind != "create" || (role != OrganizationOwner && role != OrganizationAdmin) {
				return Operation{}, false, ErrNotFound
			}
			if _, err := OrganizationRoleTx(ctx, tx, r.OrganizationID, r.OwnerPrincipalID); err != nil {
				return Operation{}, false, err
			}
		}
	}
	type placementIntent struct {
		Mode, WorkerID, RuntimeInstanceID string
	}
	var intent *placementIntent
	if r.Placement != nil {
		intent = &placementIntent{r.Placement.Mode, r.Placement.WorkerID, r.Placement.RuntimeInstanceID}
	}
	target := struct {
		Kind, MachineID, Name, TemplateID, DesiredPower string
		OrganizationID, OwnerPrincipalID, Visibility    string
		IdlePolicy                                      json.RawMessage
		KeepRunning, Heavy, Allocate                    bool
		Locks                                           []Lock
		RuntimeInstanceID                               string           `json:",omitempty"`
		ForkChildren                                    []string         `json:",omitempty"`
		WorkerID                                        string           `json:",omitempty"`
		Placement                                       *placementIntent `json:",omitempty"`
	}{r.Kind, r.MachineID, r.Name, r.TemplateID, r.DesiredPower, r.OrganizationID, r.OwnerPrincipalID, r.Visibility, idleCanonical,
		r.KeepRunning, r.Heavy, r.AllocateBinding, r.Locks, r.RuntimeInstanceID, r.ForkChildren, r.WorkerID, intent}
	fingerprint, err := mutationFingerprint(ctx, tx, envelope, target)
	if err != nil {
		return Operation{}, false, err
	}
	if found {
		if existing.Hash != fingerprint {
			return Operation{}, false, ErrIdempotency
		}
		if r.AdmitGuest != nil {
			if err := r.AdmitGuest(ctx, tx, replay, true); err != nil {
				return Operation{}, false, err
			}
		}
		return replay, true, nil
	}
	if creates || rt.IsNativeFork(r.Kind) {
		if err := prepareMachineOwnership(ctx, tx, &r); err != nil {
			return Operation{}, false, err
		}
		count := 1
		if rt.IsNativeFork(r.Kind) {
			count = len(r.ForkChildren)
		}
		if err := CheckOrganizationMachineQuotaTx(ctx, tx, r.OrganizationID, count); err != nil {
			return Operation{}, false, err
		}
	}
	if r.ResolveSnapshotRestore != nil {
		if r.Kind != "restore" || r.MachineID != "" {
			return Operation{}, false, ErrInvalid
		}
		resolved, err := r.ResolveSnapshotRestore(ctx, tx)
		if err != nil {
			return Operation{}, false, err
		}
		if !oneOf(resolved.Kind, "restore", rt.VMRestore) {
			return Operation{}, false, ErrInvalid
		}
		request, err = ensureJSON(resolved.Request, "{}")
		if err != nil {
			return Operation{}, false, err
		}
		bindingSpec = request
		r.Kind, r.TemplateID, r.RuntimeInstanceID = resolved.Kind, resolved.TemplateID, resolved.RuntimeInstanceID
		r.DesiredPower, r.MachineSpec, r.DefaultIdlePolicy = resolved.DesiredPower, resolved.MachineSpec, resolved.DefaultIdlePolicy
	}
	if r.ResolveCreateDefaults != nil {
		if r.Kind != "create" {
			return Operation{}, false, ErrInvalid
		}
		resolved, defaultIdle, err := r.ResolveCreateDefaults(ctx, tx)
		if err != nil {
			return Operation{}, false, err
		}
		request, err = ensureJSON(resolved, "{}")
		if err != nil {
			return Operation{}, false, err
		}
		r.DefaultIdlePolicy = defaultIdle
		if r.UseCreateRuntime {
			var selected struct {
				RuntimeInstanceID string `json:"runtime_instance_id"`
			}
			if err := json.Unmarshal([]byte(request), &selected); err != nil || selected.RuntimeInstanceID == "" {
				return Operation{}, false, ErrInvalid
			}
			if r.RuntimeInstanceID != "" && r.RuntimeInstanceID != selected.RuntimeInstanceID {
				return Operation{}, false, ErrConflict
			}
			r.RuntimeInstanceID = selected.RuntimeInstanceID
		}
	}
	if len(r.IdlePolicy) == 0 && len(r.DefaultIdlePolicy) != 0 {
		idle, err = ensureJSON(r.DefaultIdlePolicy, "{}")
		if err != nil {
			return Operation{}, false, err
		}
	}
	if err := checkWritable(ctx, tx); err != nil {
		return Operation{}, false, err
	}

	id, err := NewID("op_")
	if err != nil {
		return Operation{}, false, err
	}
	now := time.Now().UTC()
	op := Operation{
		OrganizationID: r.IdempotencyOrganizationID, ID: id, ControlEpoch: r.Epoch, PrincipalID: r.PrincipalID, Kind: r.Kind, MachineID: r.MachineID,
		State: Queued, Stage: "accepted", Effect: EffectNone, Request: json.RawMessage(request),
		CreatedAt: now, UpdatedAt: now, Version: 1, Heavy: r.Heavy,
	}
	if r.RequireGuestSelfDeleteReceipt {
		op.Stage = GuestSelfDeleteReceiptPending
	}
	var prior Machine
	if r.MachineID != "" {
		prior, err = readMachine(ctx, tx, r.MachineID)
		if err != nil {
			return Operation{}, false, err
		}
		if err := checkMachineExpected(prior, r.ExpectedRevision, r.ExpectedGeneration); err != nil {
			return Operation{}, false, err
		}
		if r.ExpectedPowerState != "" {
			if err := RequirePowerState(prior.CurrentBinding, r.ExpectedPowerState); err != nil {
				return Operation{}, false, err
			}
		}
	}
	op.MachineName = prior.Name
	if creates {
		op.MachineID, err = NewID("m_")
		if err != nil {
			return Operation{}, false, err
		}
		op.MachineName = r.Name
	}
	route := rt.BundleRoute{WorkerID: prior.WorkerID}
	if prior.CurrentBinding != nil {
		route = prior.CurrentBinding.BundleRoute()
		if r.Kind == "fork" && !route.Legacy() {
			if !validateLabel(r.Name, 255) {
				return Operation{}, false, ErrInvalid
			}
			r.Kind, op.Kind = rt.IndependentFork, rt.IndependentFork
			r.ForkChildren = []string{r.Name}
			creates, fromSource = false, false
			op.MachineID, op.MachineName = prior.ID, prior.Name
		}
		if r.Kind == "start" && prior.CurrentBinding.PowerState == PowerStandby {
			return Operation{}, false, fmt.Errorf("%w: use wake to resume a standby machine", ErrPowerState)
		}
		if !route.Legacy() && rt.CapturesLiveState(r.Kind) && !(rt.IsNativeFork(r.Kind) && prior.CurrentBinding.PowerState == PowerStopped) {
			var spec struct {
				LiveComputeGrowth bool `json:"live_compute_growth"`
			}
			if err := json.Unmarshal(prior.Spec, &spec); err != nil {
				return Operation{}, false, err
			}
			if spec.LiveComputeGrowth {
				return Operation{}, false, &rt.CapabilityError{Capability: rt.FullStateOperationCapability(r.Kind), Status: rt.LiveGrowthCaptureStatus()}
			}
		}
	}
	if r.RuntimeInstanceID != "" {
		route, err = loadRuntimeRoute(ctx, tx, r.RuntimeInstanceID)
		if err != nil {
			return Operation{}, false, err
		}
	}
	if r.Kind == rt.VMSnapshotDelete {
		// A storage release uses the current endpoint of the original runtime.
		// The capture's original bundle remains part of the Worker release proof.
		var instanceID string
		if err := tx.QueryRowContext(ctx, `SELECT runtime_instance_id FROM vm_snapshot_provenance
			WHERE snapshot_id=json_extract(?,'$.snapshot_id')`, request).Scan(&instanceID); err != nil {
			return Operation{}, false, notFound(err)
		}
		route, err = loadRuntimeRoute(ctx, tx, instanceID)
		if err != nil {
			return Operation{}, false, err
		}
	} else if r.Kind == rt.VMRestore || r.Kind == rt.VMRollback {
		pinned, err := snapshotRuntimeRoute(ctx, tx, request)
		if err != nil {
			return Operation{}, false, err
		}
		if route.Key() != pinned.Key() {
			return Operation{}, false, fmt.Errorf("%w: StatePoint requires its original Worker route and Bundle", ErrConflict)
		}
	}
	reservation, err := operationPlacementRequest(ctx, tx, r, prior, route, op.Request)
	if err != nil {
		return Operation{}, false, err
	}
	selection := placementSelection{BundleRoute: route}
	preferKernelCow := func(selected placementSelection) bool {
		return r.PreferKernelCow && (r.Placement == nil || selected.profile != nil && slices.Contains(selected.profile.Capabilities, rt.KernelCowLaunchCapability))
	}
	var warm TransitionRequest
	var placedNetwork *rt.LaunchNetwork
	var warmNetworkSelection *rt.LaunchNetwork
	canClaimWarm := r.Kind == "create" && r.ClaimWarm != nil
	if canClaimWarm {
		canClaimWarm, err = permitsWarmNetworkClaim(r.Request)
		if err != nil {
			return Operation{}, false, err
		}
		if canClaimWarm {
			var plan struct {
				Network *rt.LaunchNetwork `json:"network"`
			}
			if err := json.Unmarshal(op.Request, &plan); err != nil {
				return Operation{}, false, err
			}
			warmNetworkSelection = plan.Network
		}
	}
	tryWarm := func(selected placementSelection, hostBoot string) (bool, error) {
		if !canClaimWarm || hostBoot == "" && selected.Owner() != LocalWorkerID {
			return false, nil
		}
		// Claim a compatible ready slot even at full capacity.
		// Only try the negotiated profile if that slot is unavailable.
		candidate := op
		candidate.OrganizationID = r.OrganizationID
		network, eligible := selected.warmNetwork(warmNetworkSelection, r.UseRuntimeDefaultNetwork)
		if !eligible {
			return false, nil
		}
		if network != nil {
			candidate.Request, err = resolvedCreateRequest(candidate.Request, "", false, network)
			if err != nil {
				return false, err
			}
		}
		warm, err = r.ClaimWarm(ctx, tx, &candidate, selected.BundleRoute, hostBoot, r.WarmSize)
		if err == nil && warm.WarmRuntimeName == "" && preferKernelCow(selected) {
			candidate.Request, err = resolvedCreateRequest(candidate.Request, "", true, nil)
			if err != nil {
				return false, err
			}
			warm, err = r.ClaimWarm(ctx, tx, &candidate, selected.BundleRoute, hostBoot, r.WarmSize)
		}
		if err == nil && warm.WarmRuntimeName != "" {
			op.Request = candidate.Request
			if network != nil {
				// Remote cold restarts resolve topology again on the owning node.
				placedNetwork = &rt.LaunchNetwork{NetworkID: network.NetworkID, Mode: network.Mode}
			}
		}
		return warm.WarmRuntimeName != "", err
	}
	if reservation != nil {
		selection, err = selectPlacement(ctx, tx, op.ControlEpoch, op.Kind, *reservation, now, tryWarm)
		if err != nil {
			return Operation{}, false, err
		}
		route = selection.BundleRoute
	} else if _, err := tryWarm(selection, ""); err != nil {
		return Operation{}, false, err
	}
	if r.Kind == "create" && (reservation != nil || r.PreferKernelCow) {
		op.Request, err = resolvedCreateRequest(op.Request, route.InstanceID, warm.WarmRuntimeName == "" && preferKernelCow(selection), placedNetwork)
		if err != nil {
			return Operation{}, false, err
		}
	}
	if r.Kind == "create" && (reservation != nil || r.PreferKernelCow || warm.WarmRuntimeName != "") {
		request = string(op.Request)
		bindingSpec = request
	}
	op.RuntimeName = warm.WarmRuntimeName
	if warm.WarmRuntimeName != "" && r.OrganizationID != "" {
		op.Heavy = false
	}
	if r.WorkerID != "" && r.WorkerID != route.Owner() || prior.ID != "" && prior.WorkerID != route.Owner() {
		return Operation{}, false, fmt.Errorf("%w: requested Worker differs from the pinned runtime owner", ErrConflict)
	}
	if r.Kind == rt.VolumeOperation {
		var volumeRoute rt.VolumeRoute
		if err := json.Unmarshal([]byte(request), &volumeRoute); err != nil {
			return Operation{}, false, err
		}
		if route.Legacy() || volumeRoute.RuntimeInstanceID != route.InstanceID || volumeRoute.RuntimeBundleID != route.BundleID {
			return Operation{}, false, fmt.Errorf("%w: volume requires its original Worker route and Bundle", ErrConflict)
		}
	}
	op.WorkerID, op.RuntimeInstanceID, op.RuntimeBundleID, op.LocalInstanceID = route.Owner(), route.InstanceID, route.BundleID, route.LocalID()
	if !route.Legacy() || route.Owner() != LocalWorkerID || rt.FullStateOperationCapability(r.Kind) != "" {
		if r.AdmitRuntime == nil {
			return Operation{}, false, rt.ErrUnsupported
		}
		if err := r.AdmitRuntime(route, r.Kind); err != nil {
			return Operation{}, false, err
		}
	}
	if !route.Legacy() && (rt.NativePowerCapability(r.Kind) != "" || rt.IsNativeFork(r.Kind) || r.Kind == "delete") {
		if r.ExpectedGeneration < 1 {
			return Operation{}, false, fmt.Errorf("%w: native operation requires an expected binding generation", ErrInvalid)
		}
		if prior.CurrentBinding == nil || r.AdmitNative == nil {
			if rt.IsNativeFork(r.Kind) {
				return Operation{}, false, rt.FullStateUnavailable(r.Kind, false)
			}
			if r.Kind == "delete" {
				return Operation{}, false, rt.ErrUnsupported
			}
			return Operation{}, false, rt.NativePowerUnavailable(r.Kind)
		}
		if err := r.AdmitNative(*prior.CurrentBinding, r.Kind); err != nil {
			return Operation{}, false, err
		}
	}
	// Serialize provisioned local capacity with allocation and idempotency. Decreasing
	// a ratio leaves existing machines usable and only limits further growth.
	var limit *placement.Resources
	var needObservation bool
	var before placement.Resources
	if op.WorkerID == LocalWorkerID && capacityOperation {
		var raw sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT json_extract(settings_json,'$.oversubscription') FROM meta WHERE id=1").Scan(&raw)
		if err != nil {
			return Operation{}, false, err
		}

		if raw.Valid {
			var saved placement.LocalCapacity
			if err := json.Unmarshal([]byte(raw.String), &saved); err != nil {
				return Operation{}, false, err
			}
			if observed != nil {
				observed.CapacityRatios = saved.CapacityRatios
				observed.Scale()
			}
			limit = &saved.Effective
		}
		if observed != nil {
			limit = &observed.Effective
		}
		needObservation = limit == nil && observationErr != nil
		if limit != nil || needObservation {
			before, err = localMachineRequests(ctx, tx, LocalWorkerID)
			if err != nil {
				return Operation{}, false, err
			}
		}
	}
	if creates {
		if fromSource {
			op.SourceMachineID = prior.ID
			if r.TemplateID == "" {
				r.TemplateID = prior.TemplateID
			}
		}
		if r.Kind == "create" {
			var visible int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM available_templates WHERE id=?`, r.TemplateID).Scan(&visible); err != nil {
				return Operation{}, false, notFound(err)
			}
		} else if _, err := readTemplate(ctx, tx, r.TemplateID); err != nil {
			return Operation{}, false, err
		}
		desired := r.DesiredPower
		if desired == "" {
			desired = "stopped"
		}
		spec := request
		if r.Kind == rt.VMRestore {
			spec, err = ensureJSON(r.MachineSpec, "{}")
			if err != nil {
				return Operation{}, false, err
			}
			bindingSpec = spec
		}
		if fromSource {
			spec = string(prior.Spec)
			if len(r.IdlePolicy) == 0 {
				idle = string(prior.IdlePolicy)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO machines
			(id, name, template_id, revision, binding_generation, desired_power, spec_json, idle_policy_json, keep_running, last_user_activity_at, worker_id, creator_principal_id)
			VALUES (?, ?, ?, 1, 0, ?, ?, ?, ?, ?, ?, ?)`, op.MachineID, r.Name, r.TemplateID, desired, spec, idle, r.KeepRunning, now.UnixMilli(), op.WorkerID, nullable(r.PrincipalID)); err != nil {
			if errors.Is(uniqueConflict(err), ErrConflict) {
				return Operation{}, false, fmt.Errorf("%w: machine name %q is already in use", ErrConflict, r.Name)
			}
			return Operation{}, false, err
		}
		if err = insertMachineOwnership(ctx, tx, op.MachineID, r); err != nil {
			return Operation{}, false, err
		}
		if err = SeedLifecycle(ctx, tx, op.MachineID, op.SourceMachineID, r.Request, op.ID, r.OrganizationID); err != nil {
			return Operation{}, false, err
		}
		if err = seedDefaultHTTPS(ctx, tx, op.MachineID, op.SourceMachineID, r.Kind, r.MachineSpec, r.OrganizationID); err != nil {
			return Operation{}, false, err
		}
		if r.Kind == "restore" && len(r.MachineSpec) != 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE machines SET spec_json=json_set(spec_json,'$.environment',json_extract(?,'$.environment'))
				WHERE id=? AND json_type(?,'$.environment')='object'`, string(r.MachineSpec), op.MachineID, string(r.MachineSpec)); err != nil {
				return Operation{}, false, err
			}
		}
		if err = SeedMachineSpec(ctx, tx, op.MachineID, op.SourceMachineID, r.Name, op.Kind, r.Request, r.MachineSpec, now, r.PrincipalID, r.CredentialID); err != nil {
			return Operation{}, false, err
		}
	}

	locks := make(map[string]Lock)
	if op.MachineID != "" {
		generation := prior.BindingGeneration
		if creates {
			generation = 0
		}
		locks[op.MachineID] = Lock{MachineID: op.MachineID, ExpectedGeneration: generation, Role: "target"}
	}
	if fromSource {
		locks[prior.ID] = Lock{MachineID: prior.ID, ExpectedGeneration: prior.BindingGeneration, Role: "source"}
	}
	for _, lock := range r.Locks {
		if automatic, ok := locks[lock.MachineID]; ok {
			if lock.ExpectedGeneration != 0 && lock.ExpectedGeneration != automatic.ExpectedGeneration {
				return Operation{}, false, ErrGeneration
			}
			continue
		}
		target, err := readMachine(ctx, tx, lock.MachineID)
		if err != nil {
			return Operation{}, false, err
		}
		if err := checkMachineExpected(target, 0, lock.ExpectedGeneration); err != nil {
			return Operation{}, false, err
		}
		lock.ExpectedGeneration = target.BindingGeneration
		if lock.Role == "" {
			lock.Role = "related"
		}
		locks[lock.MachineID] = lock
	}

	if creates || r.AllocateBinding {
		if op.MachineID == "" {
			return Operation{}, false, fmt.Errorf("%w: binding allocation requires a machine", ErrInvalid)
		}
		if err := allocateBinding(ctx, tx, &op, bindingSpec, route); err != nil {
			return Operation{}, false, err
		}
	} else if prior.CurrentBinding != nil {
		op.BindingGeneration = prior.BindingGeneration
		op.BindingID = prior.CurrentBinding.ID
		op.RuntimeName = prior.CurrentBinding.RuntimeName
	}

	if !route.Legacy() && oneOf(op.Kind, "task_start", "task_cancel") {
		if (r.CredentialID == "" && r.AdmitGuest == nil) || prior.CurrentBinding == nil {
			return Operation{}, false, fmt.Errorf("%w: native task mutation requires a current binding and credential", ErrInvalid)
		}
		op.Dispatch, err = json.Marshal(map[string]string{"task_credential_id": r.CredentialID,
			"task_accepted_power": string(prior.CurrentBinding.PowerState)})
		if err != nil {
			return Operation{}, false, err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO operations
		(id, organization_id, control_epoch, principal_id, machine_id, source_machine_id, binding_id, binding_generation, runtime_name,
		kind, state, stage, request_json, dispatch_json, effect, created_at, updated_at, heavy, worker_id, runtime_instance_id, runtime_bundle_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, op.ID, nullable(op.OrganizationID), op.ControlEpoch, op.PrincipalID, nullable(op.MachineID),
		nullable(op.SourceMachineID), nullable(op.BindingID), op.BindingGeneration, op.RuntimeName, op.Kind, op.State, op.Stage,
		request, nullable(string(op.Dispatch)), op.Effect, now.UnixMilli(), now.UnixMilli(), op.Heavy,
		op.WorkerID, nullable(op.RuntimeInstanceID), nullable(op.RuntimeBundleID))
	if err != nil {
		return Operation{}, false, err
	}
	if reservation != nil && warm.WarmRuntimeName == "" {
		if err := insertPlacementReservation(ctx, tx, op, route, *reservation, 1, 0); err != nil {
			return Operation{}, false, err
		}
	}
	if rt.IsNativeFork(op.Kind) {
		if err := allocateForkChildren(ctx, tx, &op, prior, r.ForkChildren, route, locks); err != nil {
			return Operation{}, false, err
		}
		for i, child := range op.Children {
			if err := insertMachineOwnership(ctx, tx, child.MachineID, r); err != nil {
				return Operation{}, false, err
			}
			if err := seedDefaultHTTPS(ctx, tx, child.MachineID, prior.ID, op.Kind, nil); err != nil {
				return Operation{}, false, err
			}
			if err := SeedMachineSpec(ctx, tx, child.MachineID, prior.ID, r.ForkChildren[i], op.Kind, op.Request, nil, now, r.PrincipalID, r.CredentialID); err != nil {
				return Operation{}, false, err
			}
		}
	}
	if r.AdmitGuest != nil {
		if err := r.AdmitGuest(ctx, tx, op, false); err != nil {
			return Operation{}, false, err
		}
	}
	if r.OnAccepted != nil {
		if err := r.OnAccepted(ctx, tx, op); err != nil {
			return Operation{}, false, err
		}
	}
	machineIDs := make([]string, 0, len(locks))
	for machineID := range locks {
		machineIDs = append(machineIDs, machineID)
	}
	sort.Strings(machineIDs)
	for _, machineID := range machineIDs {
		lock := locks[machineID]
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation_locks (machine_id, operation_id, expected_generation, role)
			VALUES (?, ?, ?, ?)`, machineID, op.ID, lock.ExpectedGeneration, lock.Role); err != nil {
			return Operation{}, false, err
		}
		if prior.ID == machineID {
			if _, err := tx.ExecContext(ctx, "UPDATE machines SET revision = revision + 1 WHERE id = ?", machineID); err != nil {
				return Operation{}, false, err
			}
		}
		if warm.WarmRuntimeName == "" {
			if err := appendMachineEvent(ctx, tx, machineID, op.ID, op.Kind == "delete"); err != nil {
				return Operation{}, false, err
			}
		}
	}
	if limit != nil || needObservation {
		after, err := localMachineRequests(ctx, tx, LocalWorkerID)
		if err != nil {
			return Operation{}, false, err
		}
		if needObservation {
			if after.VCPUs > before.VCPUs || after.MemoryMiB > before.MemoryMiB || after.StorageBytes > before.StorageBytes {
				return Operation{}, false, observationErr
			}
		} else if after.VCPUs > limit.VCPUs && after.VCPUs > before.VCPUs || after.MemoryMiB > limit.MemoryMiB && after.MemoryMiB > before.MemoryMiB ||
			after.StorageBytes > limit.StorageBytes && after.StorageBytes > before.StorageBytes {
			return Operation{}, false, fmt.Errorf("%w: local machine requests exceed the configured oversubscription budget", rt.ErrResourcePressure)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO idempotency (control_epoch, principal_id, scope, key, request_hash, operation_id)
		VALUES (?, ?, ?, ?, ?, ?)`, r.Epoch, r.PrincipalID, envelope.StorageScope(), r.Key, fingerprint, op.ID); err != nil {
		return Operation{}, false, err
	}
	if warm.WarmRuntimeName != "" && r.OrganizationID != "" {
		intent, marshalErr := json.Marshal(struct {
			WarmAdmission WarmAdmission `json:"warm_admission"`
		}{WarmAdmission{Observation: *warm.Observation, Native: *warm.Observation.Native, Result: warm.Result}})
		if marshalErr != nil {
			return Operation{}, false, marshalErr
		}
		op, err = s.TransitionTx(ctx, tx, op.ID, TransitionRequest{
			State: Dispatching, Stage: "warm_organization_network", Dispatch: intent,
		})
	} else if warm.WarmRuntimeName != "" {
		warm.warmClaim = true
		op, err = s.TransitionTx(ctx, tx, op.ID, warm)
	} else {
		err = appendOperationEvent(ctx, tx, op)
	}
	if err != nil {
		return Operation{}, false, err
	}
	return op, false, s.Commit(ctx, tx)
}

func checkMachineExpected(m Machine, revision, generation int64) error {
	if m.DeletedAt != nil {
		return ErrNotFound
	}
	if m.ActiveOperationID != "" {
		return &ActiveOperationError{MachineID: m.ID, OperationID: m.ActiveOperationID}
	}
	if revision != 0 && revision != m.Revision {
		return ErrRevision
	}
	if generation != 0 && generation != m.BindingGeneration {
		return ErrGeneration
	}
	return nil
}

func allocateBinding(ctx context.Context, tx *sql.Tx, op *Operation, request string, route rt.BundleRoute) error {
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(generation), 0) + 1 FROM runtime_bindings WHERE machine_id = ?",
		op.MachineID).Scan(&op.BindingGeneration); err != nil {
		return err
	}
	var err error
	op.BindingID, err = NewID("bind_")
	if err != nil {
		return err
	}
	if op.RuntimeName == "" {
		op.RuntimeName, err = NewID("sbox_")
		if err != nil {
			return err
		}
	}
	namespace, err := NewID("ns_")
	if err != nil {
		return err
	}
	canonical, err := canonicalJSON(json.RawMessage(request))
	if err != nil {
		return err
	}
	digest := sha256.Sum256(canonical)
	_, err = tx.ExecContext(ctx, `INSERT INTO runtime_bindings
		(id, machine_id, generation, runtime_name, status, task_namespace, spec_hash, runtime_instance_id, runtime_bundle_id, worker_id)
		VALUES (?, ?, ?, ?, 'candidate', ?, ?, ?, ?, ?)`, op.BindingID, op.MachineID, op.BindingGeneration,
		op.RuntimeName, namespace, hex.EncodeToString(digest[:]), nullable(route.InstanceID), nullable(route.BundleID), route.Owner())
	if err != nil || route.BundleID == "" {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO runtime_bundle_refs(bundle_id, owner_kind, owner_id) VALUES (?, 'binding', ?)`, route.BundleID, op.BindingID)
	return err
}

func (s *Store) Transition(ctx context.Context, id string, r TransitionRequest) (Operation, error) {
	return WriteResult(ctx, s, func(tx *sql.Tx) (Operation, error) { return s.TransitionTx(ctx, tx, id, r) })
}

func (s *Store) TransitionTx(ctx context.Context, tx *sql.Tx, id string, r TransitionRequest) (Operation, error) {
	op, err := readOperation(ctx, tx, id)
	if err != nil {
		return Operation{}, err
	}
	if op.Kind == rt.MigrateMachine || r.ExpectedVersion != 0 && r.ExpectedVersion != op.Version {
		return Operation{}, ErrOperationState
	}
	receiptPending := op.State == Queued && op.Stage == GuestSelfDeleteReceiptPending
	if receiptPending && r.State != Cancelled && !r.confirmGuestSelfDeleteReceipt {
		return Operation{}, ErrOperationState
	}
	if !r.warmClaim && !(receiptPending && r.confirmGuestSelfDeleteReceipt && r.State == Queued) && !allowedTransition(op, r.State) && !verifiedForkCancellation(op, r) &&
		!snapshotTransferCancellation(op, r) && !verifiedManagedAutomationSnapshotCancellation(op, r) {
		return Operation{}, fmt.Errorf("%w: %s to %s", ErrOperationState, op.State, r.State)
	}
	if r.Stage == "" {
		return Operation{}, fmt.Errorf("%w: operation stage is required", ErrInvalid)
	}
	if r.State == Dispatching || (r.State == Observing && len(r.Dispatch) != 0) {
		if err := checkDispatch(ctx, tx, op, r); err != nil {
			return Operation{}, err
		}
	}
	machineIDs, err := verifyOperationLocks(ctx, tx, op)
	if err != nil {
		return Operation{}, err
	}
	var binding Binding
	if op.BindingID != "" {
		binding, err = readBinding(ctx, tx, op.BindingID)
		if err != nil {
			return Operation{}, err
		}
		if binding.MachineID != op.MachineID || binding.Generation != op.BindingGeneration || binding.RuntimeName != op.RuntimeName ||
			(binding.Status == "retired" && !op.SourceLockReleased) {
			return Operation{}, ErrGeneration
		}
	}
	if r.Observation != nil {
		if binding.ID == "" {
			return Operation{}, fmt.Errorf("%w: no operation binding to observe", ErrInvalid)
		}
		if _, err := persistObservation(ctx, tx, binding, *r.Observation); err != nil {
			return Operation{}, err
		}
	}
	if r.PromoteBinding {
		// The VM creation and start can apply even when its image workload fails.
		workloadFailedAfterCreate := op.Kind == "create" && r.State == Failed && r.Effect == EffectApplied &&
			r.DesiredPower == "running" && r.Observation != nil && r.Observation.ObservedState == "running" &&
			r.Observation.Availability == "ready" && len(r.Observation.RuntimeIdentity) != 0 &&
			r.Observation.WorkloadError != nil && *r.Observation.WorkloadError != ""
		if (r.State != Succeeded && !workloadFailedAfterCreate) || r.MarkDeleted || binding.ID == "" || !oneOf(binding.Status, "candidate", "unknown") {
			return Operation{}, fmt.Errorf("%w: binding promotion requires a confirmed eligible candidate", ErrInvalid)
		}
		if err := promoteBinding(ctx, tx, binding); err != nil {
			return Operation{}, err
		}
	}
	if r.MarkDeleted {
		if r.State != Succeeded || op.Kind != "delete" || op.MachineID == "" {
			return Operation{}, fmt.Errorf("%w: deletion requires a successful delete operation", ErrInvalid)
		}
		if err := deleteMachine(ctx, tx, op.MachineID); err != nil {
			return Operation{}, err
		}
	}
	if r.DesiredPower != "" && op.MachineID != "" {
		if _, err := tx.ExecContext(ctx, "UPDATE machines SET desired_power = ? WHERE id = ? AND deleted_at IS NULL", r.DesiredPower, op.MachineID); err != nil {
			return Operation{}, err
		}
	}
	if r.Apply != nil {
		if err := r.Apply(ctx, tx); err != nil {
			return Operation{}, err
		}
	}
	forkEvents, err := advanceNativeFork(ctx, tx, &op, r)
	if err != nil {
		return Operation{}, err
	}

	if r.Effect != "" {
		op.Effect = r.Effect
	}
	if r.SourceDisposition != "" {
		if !oneOf(string(r.SourceDisposition), string(SourceRunning), string(SourceStandby), string(SourceHeld), string(SourceExited), string(SourceUnknown)) {
			return Operation{}, fmt.Errorf("%w: invalid source disposition", ErrInvalid)
		}
		op.SourceDisposition = r.SourceDisposition
	}
	if r.State == RecoveryRequired {
		op.Effect = EffectUnknown
	}
	fencedActivationFailure := r.FencedActivationFailure && r.State == Failed && r.Effect == EffectUnknown &&
		len(op.Dispatch) != 0 && binding.RuntimeInstanceID != "" && binding.RuntimeBundleID != "" &&
		(rt.IsNativeFork(op.Kind) || op.Kind == rt.VMRestore || op.Kind == "start") &&
		!slices.ContainsFunc(op.Children, func(child OperationChild) bool { return child.State == "ready" })
	if !oneOf(op.Effect, EffectNone, EffectApplied, EffectPartial, EffectUnknown) ||
		(oneOf(r.State, Succeeded, Failed, Cancelled) && op.Effect == EffectUnknown && !fencedActivationFailure) ||
		(r.FencedActivationFailure && !fencedActivationFailure) ||
		(r.State == Cancelled && op.Effect != EffectNone) {
		return Operation{}, fmt.Errorf("%w: invalid effect for operation state", ErrInvalid)
	}
	for _, raw := range []json.RawMessage{r.Dispatch, r.Result, r.Error} {
		if len(raw) > 0 && !json.Valid(raw) {
			return Operation{}, fmt.Errorf("%w: invalid operation evidence JSON", ErrInvalid)
		}
	}
	if len(r.Dispatch) > 0 {
		op.Dispatch = r.Dispatch
	}
	if len(r.Result) > 0 {
		op.Result = r.Result
	}
	if len(r.Error) > 0 {
		op.Error = r.Error
	}
	if r.WakePending != nil {
		op.WakePending = *r.WakePending
	}
	if r.State == Succeeded && len(r.Error) == 0 {
		op.Error = nil
	}
	op.State = r.State
	op.Stage = r.Stage
	op.UpdatedAt = time.Now().UTC()
	op.Version++

	_, err = tx.ExecContext(ctx, `UPDATE operations SET state = ?, stage = ?, effect = ?, dispatch_json = ?,
		result_json = ?, error_json = ?, updated_at = ?, version = ?, wake_pending = ?, source_disposition = ?, source_lock_released = ? WHERE id = ?`,
		op.State, op.Stage, op.Effect, rawValue(op.Dispatch), rawValue(op.Result), rawValue(op.Error),
		op.UpdatedAt.UnixMilli(), op.Version, op.WakePending, nullable(string(op.SourceDisposition)), op.SourceLockReleased, op.ID)
	if err != nil {
		return Operation{}, err
	}
	if err := transitionPlacement(ctx, tx, op, r); err != nil {
		return Operation{}, err
	}
	if r.State == RecoveryRequired && binding.Status == "candidate" {
		if _, err := tx.ExecContext(ctx, "UPDATE runtime_bindings SET status = 'unknown' WHERE id = ?", binding.ID); err != nil {
			return Operation{}, err
		}
	}
	if op.Terminal() {
		if !r.PromoteBinding && oneOf(binding.Status, "candidate", "unknown") {
			if op.State == Succeeded {
				return Operation{}, fmt.Errorf("%w: successful operation has an uncommitted candidate", ErrInvalid)
			}
			if _, err := tx.ExecContext(ctx, "UPDATE runtime_bindings SET status = 'retired' WHERE id = ?", binding.ID); err != nil {
				return Operation{}, err
			}
			if (op.Effect == EffectNone || fencedActivationFailure && op.Kind == rt.VMRestore) && op.BindingGeneration == 1 {
				if err := deleteMachine(ctx, tx, op.MachineID); err != nil {
					return Operation{}, err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM operation_locks WHERE operation_id = ?", op.ID); err != nil {
			return Operation{}, err
		}
	}
	if err := appendOperationEvent(ctx, tx, op); err != nil {
		return Operation{}, err
	}
	if r.Observation != nil || r.DesiredPower != "" || op.Terminal() {
		forkEvents = append(forkEvents, machineIDs...)
	}
	sort.Strings(forkEvents)
	for _, machineID := range slices.Compact(forkEvents) {
		if err := appendMachineEvent(ctx, tx, machineID, op.ID, op.Kind == "delete"); err != nil {
			return Operation{}, err
		}
	}
	return op, nil
}

func allowedTransition(op Operation, next string) bool {
	switch op.State {
	case Queued:
		return oneOf(next, Dispatching, Cancelled) && (next != Cancelled || !op.WakePending)
	case Dispatching:
		return oneOf(next, Dispatching, Observing, RecoveryRequired)
	case Observing:
		return oneOf(next, Observing, Succeeded, Failed, RecoveryRequired)
	case RecoveryRequired:
		return next == Observing
	default:
		return false
	}
}

func checkDispatch(ctx context.Context, tx *sql.Tx, op Operation, request TransitionRequest) error {
	if err := checkWritable(ctx, tx); err != nil {
		return err
	}
	if len(request.Dispatch) == 0 && len(op.Dispatch) == 0 {
		return fmt.Errorf("%w: dispatch requires durable outgoing intent", ErrInvalid)
	}
	if op.State != Queued || !op.Heavy {
		return nil
	}
	limit := request.MaxHeavy
	if limit <= 0 {
		limit = 1
	}
	var count int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM operations
		WHERE heavy=1 AND source_lock_released=0 AND (state IN ('dispatching','observing','recovery_required') OR
            (state='queued' AND (created_at,id)<(?,?)))`, op.CreatedAt.UnixMilli(), op.ID).Scan(&count)
	if err != nil {
		return err
	}
	if count >= limit {
		return ErrHeavyBusy
	}
	return nil
}

func verifyOperationLocks(ctx context.Context, tx *sql.Tx, op Operation) ([]string, error) {
	machines, err := queryRows(ctx, tx, `SELECT l.machine_id, l.expected_generation, m.binding_generation
		FROM operation_locks l JOIN machines m ON m.id = l.machine_id WHERE l.operation_id = ? ORDER BY l.machine_id`, func(row scanner) (string, error) {
		var id string
		var expected, actual int64
		err := row.Scan(&id, &expected, &actual)
		if err == nil && expected != actual {
			err = ErrGeneration
		}
		return id, err
	}, op.ID)
	if err != nil {
		return nil, err
	}
	if (op.MachineID != "" && !op.SourceLockReleased && !slices.Contains(machines, op.MachineID)) ||
		(op.SourceMachineID != "" && !slices.Contains(machines, op.SourceMachineID)) {
		return nil, ErrGeneration
	}
	for _, child := range op.Children {
		if child.State == "pending" && !slices.Contains(machines, child.MachineID) {
			return nil, ErrGeneration
		}
	}
	return machines, nil
}

func promoteBinding(ctx context.Context, tx *sql.Tx, b Binding) error {
	if _, err := tx.ExecContext(ctx, "UPDATE runtime_bindings SET status = 'retired' WHERE machine_id = ? AND status = 'current'", b.MachineID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE runtime_bindings SET status = 'current' WHERE id = ?", b.ID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE machines SET current_binding_id = ?, binding_generation = ?, revision = revision + 1
		WHERE id = ? AND deleted_at IS NULL`, b.ID, b.Generation, b.MachineID)
	return err
}

func deleteMachine(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE runtime_bindings SET status = 'retired' WHERE machine_id = ? AND status = 'current'`, id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE machines SET current_binding_id = NULL,
		deleted_at = ?, revision = revision + 1, desired_power = 'deleted' WHERE id = ? AND deleted_at IS NULL`,
		time.Now().UnixMilli(), id)
	return err
}

func (s *Store) Cancel(ctx context.Context, id string) (Operation, error) {
	return s.Transition(ctx, id, TransitionRequest{State: Cancelled, Stage: "completed", Effect: EffectNone})
}

// selectedOperation resolves the visible ID and its child receipts in one snapshot.
func (s *Store) selectedOperation(ctx context.Context, query string, args ...any) (op Operation, err error) {
	err = s.withReadTx(ctx, func(tx *sql.Tx) error {
		op, err = readSelectedOperation(ctx, tx, query, args...)
		return err
	})
	return
}

func (s *Store) ActiveOperation(ctx context.Context, machineID string) (Operation, error) {
	return s.selectedOperation(ctx, "SELECT operation_id FROM operation_locks WHERE machine_id=?", machineID)
}

// HeavyInFlight reports dispatched heavy operations whose effects remain in
// flight or ambiguous, including across process restarts.
func (s *Store) HeavyInFlight(ctx context.Context) (int, error) {
	var count int
	err := s.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM operations
		WHERE heavy = 1 AND source_lock_released = 0 AND state IN ('dispatching', 'observing', 'recovery_required')`).Scan(&count)
	return count, err
}

// Record route-dependent defaults after the idempotency check in the same
// transaction as placement, warm claim and machine creation.
func resolvedCreateRequest(request json.RawMessage, runtimeID string, kernelCow bool, network *rt.LaunchNetwork) (json.RawMessage, error) {
	var resolved map[string]json.RawMessage
	if err := json.Unmarshal(request, &resolved); err != nil || resolved == nil {
		return nil, ErrInvalid
	}
	if runtimeID != "" {
		resolved["runtime_instance_id"], _ = json.Marshal(runtimeID)
	}
	if kernelCow {
		resolved["memory_fork_profile"], _ = json.Marshal(rt.KernelCowProfile)
	}
	if network != nil {
		resolved["network"], _ = json.Marshal(network)
	}
	return json.Marshal(resolved)
}
