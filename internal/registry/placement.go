package registry

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"sandbox-platform/internal/placement"
	rt "sandbox-platform/internal/runtime"
)

type placementCandidate struct {
	route      rt.BundleRoute
	profile    placement.RuntimeProfile
	registered bool
}

type workerPlacement struct {
	id, mode, workerStatus, maintenancePhase string
	routes                                   []placementCandidate
}

// placementWorkers reads registration and security facts from the acceptance
// transaction. Sample profiles can restrict these facts, never replace them.
func placementWorkers(ctx context.Context, tx *sql.Tx) ([]workerPlacement, error) {
	rows, err := tx.QueryContext(ctx, `SELECT w.id, w.desired_mode, w.observed_status, COALESCE(m.phase,''),
		COALESCE(i.id,''), COALESCE(i.local_instance_id,''), COALESCE(i.runtime_bundle_id,''),
		COALESCE(json_extract(b.manifest_json,'$.contracts.state_reader_id'),''),
		COALESCE(i.status='registered' AND b.security_status IN ('unknown','active','legacy-allowed','ready'),0)
		FROM workers w LEFT JOIN worker_maintenance m ON m.worker_id=w.id
		LEFT JOIN runtime_instances i ON i.worker_id=w.id
		LEFT JOIN runtime_bundles b ON b.id=i.runtime_bundle_id
		ORDER BY w.id, i.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var workers []workerPlacement
	for rows.Next() {
		var w workerPlacement
		var c placementCandidate
		if err := rows.Scan(&w.id, &w.mode, &w.workerStatus, &w.maintenancePhase, &c.route.InstanceID, &c.route.LocalInstanceID,
			&c.route.BundleID, &c.profile.Reader, &c.registered); err != nil {
			return nil, err
		}
		c.route.WorkerID = w.id
		if len(workers) == 0 || workers[len(workers)-1].id != w.id {
			workers = append(workers, w)
		}
		if c.route.InstanceID != "" {
			workers[len(workers)-1].routes = append(workers[len(workers)-1].routes, c)
		}
	}
	return workers, rows.Err()
}

func workerPlacementRejection(ctx context.Context, tx *sql.Tx, worker workerPlacement, epoch, kind string, req placement.Request, now time.Time) (workerSample, string, error) {
	switch {
	case req.Mode == placement.Pinned && req.WorkerID != worker.id:
		return workerSample{}, "different_worker", nil
	case req.OwnerWorkerID != "" && req.OwnerWorkerID != worker.id:
		return workerSample{}, "owner_mismatch", nil
	case worker.maintenancePhase == "activating" || !workerModeAllows(worker.mode, kind):
		return workerSample{}, "maintenance", nil
	case worker.workerStatus == "identity_conflict":
		return workerSample{}, "identity_conflict", nil
	case worker.workerStatus != "ready":
		return workerSample{}, "worker_not_ready", nil
	}
	generation, err := workerGeneration(ctx, tx, worker.id, epoch)
	if errors.Is(err, ErrNotFound) {
		return workerSample{}, "enrollment_missing", nil
	}
	if err != nil {
		return workerSample{}, "", err
	}
	sample, err := readWorkerSample(ctx, tx, worker.id)
	if errors.Is(err, ErrNotFound) {
		return workerSample{}, "budget_missing", nil
	}
	if err != nil {
		return workerSample{}, "", err
	}
	maxAge := req.MaxSampleAge
	if maxAge == 0 {
		maxAge = placement.DefaultSampleAge
	}
	if sample.ControlEpoch != epoch || sample.EnrollmentGeneration != generation ||
		now.Before(sample.oldestAt) || now.Sub(sample.oldestAt) > maxAge {
		return workerSample{}, "budget_stale", nil
	}
	if err := sample.Budget.Validate(); err != nil {
		return workerSample{}, "budget_invalid", nil
	}
	if p := sample.Budget.Pressure; p != nil {
		if *sample.Budget.StorageAvailableBytes < *sample.Budget.StorageMinFreeBytes {
			return sample, "physical_storage_floor", nil
		}
		if p.Level == placement.PressureHigh || p.Level == placement.PressureCritical {
			return sample, "pressure_throttled", nil
		}
		return sample, "", nil
	}
	// Historical Nodes report host-wide PSI, which includes workloads outside
	// the Worker and cannot describe pressure in its VM slice. Their budget
	// still limits admission, and their reported availability may reduce it.
	return sample, "", nil
}

func candidateRejection(req placement.Request, candidate placementCandidate, sample workerSample) (placement.RuntimeProfile, string) {
	route := candidate.route
	if req.RuntimeInstanceID != "" && req.RuntimeInstanceID != route.InstanceID ||
		req.EligibleRuntimeIDs != nil && !slices.Contains(req.EligibleRuntimeIDs, route.InstanceID) {
		return placement.RuntimeProfile{}, "runtime_mismatch"
	}
	if !candidate.registered {
		return placement.RuntimeProfile{}, "runtime_unavailable"
	}
	if req.StorageByRuntimeID != nil {
		if _, verified := req.StorageByRuntimeID[route.InstanceID]; !verified {
			return placement.RuntimeProfile{}, "storage_capacity_unverified"
		}
	}
	for _, profile := range sample.Profiles {
		if profile.RuntimeInstanceID != route.InstanceID {
			continue
		}
		if profile.LocalInstanceID != route.LocalInstanceID || profile.BundleID != route.BundleID {
			return placement.RuntimeProfile{}, "runtime_identity_mismatch"
		}
		if req.Reader != "" && req.Reader != candidate.profile.Reader {
			return placement.RuntimeProfile{}, "reader_incompatible"
		}
		return profile, req.ProfileRejection(profile)
	}
	return placement.RuntimeProfile{}, "runtime_unobserved"
}

func placementAvailability(ctx context.Context, tx *sql.Tx, worker string, sample workerSample) (placement.Resources, error) {
	available := sample.Budget.Capacity.Subtract(sample.Budget.Allocated)
	if sample.Budget.Pressure == nil && sample.Pressure != nil {
		available.MemoryMiB = min(available.MemoryMiB, sample.Pressure.AvailableMemoryMiB)
		available.StorageBytes = min(available.StorageBytes, sample.Pressure.DiskFreeBytes)
	}
	rows, err := tx.QueryContext(ctx, `SELECT vcpus,memory_mib,storage_bytes,heavy_slots
		FROM placement_reservations WHERE worker_id=? AND phase IN ('reserved_not_sent','dispatch_started','unknown','admitted')
		UNION ALL SELECT vcpus,memory_mib,storage_bytes,0 FROM worker_access_wake_holds WHERE worker_id=? AND phase='unknown'`, worker, worker)
	if err != nil {
		return available, err
	}
	defer rows.Close()
	for rows.Next() {
		var held placement.Resources
		if err := rows.Scan(&held.VCPUs, &held.MemoryMiB, &held.StorageBytes, &held.HeavySlots); err != nil {
			return available, err
		}
		available = available.Subtract(held)
	}
	if err := rows.Err(); err != nil {
		return available, err
	}
	return available, nil
}

func afterPlacement(available, resources, headroom placement.Resources) (placement.Resources, string) {
	if !headroom.Fits(available) {
		return available, "budget_headroom"
	}
	available = available.Subtract(headroom)
	if resources.HeavySlots > available.HeavySlots {
		return available, "heavy_slots_busy"
	}
	if !resources.Fits(available) {
		return available, "budget_insufficient"
	}
	return available.Subtract(resources), ""
}

func overBudgetDimensions(want, available placement.Resources) []string {
	var dimensions []string
	if want.VCPUs > available.VCPUs {
		dimensions = append(dimensions, "vcpu")
	}
	if want.MemoryMiB > available.MemoryMiB {
		dimensions = append(dimensions, "memory")
	}
	if want.StorageBytes > available.StorageBytes {
		dimensions = append(dimensions, "storage")
	}
	if want.HeavySlots > available.HeavySlots {
		dimensions = append(dimensions, "heavy_slots")
	}
	return dimensions
}

func physicalPlacementRejection(b placement.Budget, available, resources, headroom placement.Resources) (string, []string) {
	if b.Pressure == nil {
		return "", nil
	}
	if headroom.StorageBytes > *b.StorageAvailableBytes-*b.StorageMinFreeBytes {
		return "physical_storage_floor", []string{"storage"}
	}
	memory := *b.Pressure.HeadroomBytes / (1 << 20)
	memoryOversubscribed := b.Capacity.MemoryMiB > b.Physical.MemoryMiB
	if b.MemoryOversubscribed != nil {
		memoryOversubscribed = *b.MemoryOversubscribed
	}
	if !memoryOversubscribed {
		// Preserve full-request physical admission at 1:1. The logical delta
		// represents local reservations outstanding after the Worker sample.
		uncovered := b.Capacity.Subtract(b.Allocated).MemoryMiB - available.MemoryMiB
		memory = max(0, memory-uncovered)
		if resources.MemoryMiB > max(0, memory-headroom.MemoryMiB) {
			return "physical_memory_headroom", []string{"memory"}
		}
	}
	if headroom.MemoryMiB > memory {
		return "physical_memory_headroom", []string{"memory"}
	}
	return "", nil
}

type placementRank struct {
	measured, soft, stalled, cached bool
	memory, disk                    int64
	score                           float64
}

func rankPlacement(sample workerSample, remaining placement.Resources, cached bool) placementRank {
	b := sample.Budget
	r := placementRank{score: placement.Score(b.Capacity, remaining), cached: cached}
	if p := b.Pressure; p != nil {
		r.measured, r.soft = true, p.Level == placement.PressureSoft
		r.memory = *p.HeadroomBytes / (1 << 20)
		r.disk = *b.StorageAvailableBytes - *b.StorageMinFreeBytes
	} else if p := sample.Pressure; p != nil {
		r.stalled = p.MemoryStalled || p.DiskStalled
		r.memory, r.disk = p.AvailableMemoryMiB, p.DiskFreeBytes
		free := b.Capacity.Subtract(b.Allocated)
		r.score += 2 * placement.Score(b.Capacity, placement.Resources{
			MemoryMiB: max(0, free.MemoryMiB-r.memory), StorageBytes: max(0, free.StorageBytes-r.disk),
		})
	}
	return r
}

func (r placementRank) betterThan(other placementRank) bool {
	switch {
	case r.soft != other.soft:
		return !r.soft
	case r.measured != other.measured:
		return r.measured
	case r.stalled != other.stalled:
		return !r.stalled
	case r.measured && r.memory != other.memory:
		return r.memory > other.memory
	case r.measured && other.measured && r.disk != other.disk:
		return r.disk > other.disk
	default:
		return r.score < other.score || r.score == other.score && r.cached && !other.cached
	}
}

type placementSelection struct {
	rt.BundleRoute
	profile *placement.RuntimeProfile
}

// Admission has the selected node's fresh profile. Resolve its topology here
// so a warm claim never needs a Worker round trip under the writer transaction.
func (p placementSelection) warmNetwork(request *rt.LaunchNetwork, useDefault bool) (*rt.LaunchNetwork, bool) {
	if p.profile == nil {
		return nil, true // Local Create already resolved its network.
	}
	if request == nil && p.profile.DefaultNetwork != "" && !useDefault {
		return nil, false
	}
	return p.profile.LaunchNetwork(request)
}

func permitsWarmNetworkClaim(request json.RawMessage) (bool, error) {
	var intent struct {
		Isolated bool `json:"isolated"`
		Spec     struct {
			Isolated bool     `json:"isolated"`
			Networks []string `json:"networks"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(request, &intent); err != nil {
		return false, err
	}
	// Default pool slots already have published taps. A policy-bearing
	// machine must install its rules before the network can pass traffic.
	return !intent.Isolated && !intent.Spec.Isolated && len(intent.Spec.Networks) == 0, nil
}

func selectPlacement(ctx context.Context, tx *sql.Tx, controlEpoch, kind string, req placement.Request, now time.Time, tryWarm func(placementSelection, string) (bool, error)) (placementSelection, error) {
	if err := req.Validate(); err != nil {
		return placementSelection{}, fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	workers, err := placementWorkers(ctx, tx)
	if err != nil {
		return placementSelection{}, err
	}
	rejected := &placement.Rejections{}
	var chosen placementSelection
	var chosenRank placementRank
	for _, worker := range workers {
		sample, reason, err := workerPlacementRejection(ctx, tx, worker, controlEpoch, kind, req, now)
		if err != nil {
			return placementSelection{}, err
		}
		if reason != "" || len(worker.routes) == 0 {
			if reason == "pressure_throttled" || reason == "physical_storage_floor" {
				for _, candidate := range worker.routes {
					r := placement.Rejection{WorkerID: worker.id, RuntimeInstanceID: candidate.route.InstanceID}
					if _, r.Reason = candidateRejection(req, candidate, sample); r.Reason == "" {
						r.Reason, r.PressureLevel = reason, sample.Budget.Pressure.Level
						if reason == "physical_storage_floor" {
							r.Dimensions = []string{"storage"}
						}
					}
					rejected.Candidates = append(rejected.Candidates, r)
				}
				continue
			}
			if reason == "" {
				reason = "runtime_missing"
			}
			rejected.Candidates = append(rejected.Candidates, placement.Rejection{WorkerID: worker.id, Reason: reason})
			continue
		}
		var available placement.Resources
		var readAvailable bool
		for _, candidate := range worker.routes {
			profile, reason := candidateRejection(req, candidate, sample)
			selection := placementSelection{candidate.route, &profile}
			if reason == "" && tryWarm != nil {
				if hit, err := tryWarm(selection, sample.Session.HostBootID); hit || err != nil {
					return selection, err
				}
			}
			var remaining placement.Resources
			var dimensions []string
			if reason == "" {
				if !readAvailable {
					available, err = placementAvailability(ctx, tx, worker.id, sample)
					if err != nil {
						return placementSelection{}, err
					}
					readAvailable = true
				}
				resources := req.ResourcesFor(candidate.route.InstanceID)
				remaining, reason = afterPlacement(available, resources, req.Headroom)
				switch reason {
				case "":
					reason, dimensions = physicalPlacementRejection(sample.Budget, available, resources, req.Headroom)
				case "budget_headroom":
					dimensions = overBudgetDimensions(req.Headroom, remaining)
				case "budget_insufficient":
					dimensions = overBudgetDimensions(resources, remaining)
				case "heavy_slots_busy":
					dimensions = []string{"heavy_slots"}
				}
			}
			if reason != "" {
				rejected.Candidates = append(rejected.Candidates, placement.Rejection{
					WorkerID: worker.id, RuntimeInstanceID: candidate.route.InstanceID, Reason: reason, Dimensions: dimensions,
				})
				continue
			}
			cached := req.ArtifactDigest != "" && slices.Contains(profile.CachedArtifacts, req.ArtifactDigest)
			rank := rankPlacement(sample, remaining, cached)
			if chosen.InstanceID == "" || rank.betterThan(chosenRank) {
				chosen, chosenRank = selection, rank
			}
		}
	}
	if chosen.InstanceID == "" {
		return placementSelection{}, rejected
	}
	return chosen, nil
}

func insertPlacementReservation(ctx context.Context, tx *sql.Tx, op Operation, route rt.BundleRoute, req placement.Request, attempt, nativeAttempt int64) error {
	// This digest identifies the central acceptance intent. The native wire
	// digest is added independently when the outgoing mutation is journaled.
	req.Resources = req.ResourcesFor(route.InstanceID)
	intent, err := json.Marshal(struct {
		Operation, Kind, Epoch string
		Route                  rt.BundleRoute
		Request                json.RawMessage
		Requirements           placement.Request
	}{op.ID, op.Kind, op.ControlEpoch, route, op.Request, req})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO placement_reservations
		(operation_id,attempt,native_attempt,worker_id,runtime_instance_id,bundle_id,control_epoch,request_digest,
		 vcpus,memory_mib,storage_bytes,heavy_slots,phase,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,'reserved_not_sent',?)`,
		op.ID, attempt, nativeAttempt, route.WorkerID, route.InstanceID, route.BundleID, op.ControlEpoch, fmt.Sprintf("sha256:%x", sha256.Sum256(intent)),
		req.Resources.VCPUs, req.Resources.MemoryMiB, req.Resources.StorageBytes, req.Resources.HeavySlots, time.Now().UnixMilli())
	return err
}

// operationPlacementRequest scopes every existing-resource action to the
// persisted owner and derives source compute for native Fork and Wake.
func operationPlacementRequest(ctx context.Context, tx *sql.Tx, r AcceptRequest, prior Machine, route rt.BundleRoute, request json.RawMessage) (*placement.Request, error) {
	worker := route.Owner()
	if r.Kind != "create" || r.Placement == nil {
		if err := checkWorkerEntrance(ctx, tx, worker, r.Kind); err != nil {
			return nil, err
		}
	}
	if r.Kind == rt.VMRestore {
		if r.Placement != nil || r.ResolvePlacement != nil || route.Legacy() {
			return nil, ErrInvalid
		}
		managed, err := placementWorkerManaged(ctx, tx, worker)
		if err != nil || !managed {
			return nil, err
		}
		return statePointRestorePlacement(ctx, tx, route, request, r.Heavy)
	}
	if r.Placement != nil || r.ResolvePlacement != nil {
		if r.Placement == nil || r.Kind != "create" {
			return nil, ErrInvalid
		}
		requirements := *r.Placement
		if r.ResolvePlacement != nil {
			resolved, err := r.ResolvePlacement(ctx, tx, request)
			if err != nil {
				return nil, err
			}
			if resolved == nil {
				return nil, ErrInvalid
			}
			if resolved.Mode != requirements.Mode || resolved.WorkerID != requirements.WorkerID ||
				(requirements.RuntimeInstanceID != "" && resolved.RuntimeInstanceID != requirements.RuntimeInstanceID) {
				return nil, ErrConflict
			}
			requirements = *resolved
		}
		if route.InstanceID != "" {
			if requirements.RuntimeInstanceID != "" && requirements.RuntimeInstanceID != route.InstanceID {
				return nil, ErrConflict
			}
			requirements.RuntimeInstanceID = route.InstanceID
		}
		return &requirements, nil
	}
	if route.InstanceID == "" || !rt.IsNativeFork(r.Kind) && !oneOf(r.Kind, "start", rt.Wake) {
		return nil, nil
	}
	if prior.CurrentBinding == nil || (r.Kind == "start" && prior.CurrentBinding.PowerState == PowerRunning) {
		return nil, nil
	}
	managed, err := placementWorkerManaged(ctx, tx, worker)
	if err != nil || !managed {
		return nil, err
	}
	count := int64(1)
	capability := rt.SystemBootCapability
	if rt.IsNativeFork(r.Kind) {
		count = int64(len(r.ForkChildren))
		capability = rt.FullStateOperationCapability(r.Kind)
		if r.Kind == rt.IndependentFork {
			switch prior.CurrentBinding.PowerState {
			case PowerHibernated:
				capability = rt.FullStateOperationCapability(rt.VMRestore)
			case PowerStopped:
				capability = rt.SystemBootCapability
			}
		}
	} else if r.Kind == rt.Wake {
		capability = rt.NativePowerCapability(r.Kind)
	} else if r.Kind == "start" && prior.CurrentBinding.PowerState == PowerHibernated {
		capability = rt.FullStateOperationCapability(rt.VMRestore)
	}
	req, err := ownerPlacement(prior.Spec, route, worker, capability, count, r.Heavy)
	if err != nil {
		return nil, err
	}
	dormantFork := r.Kind == rt.IndependentFork && (prior.CurrentBinding.PowerState == PowerHibernated || prior.CurrentBinding.PowerState == PowerStopped)
	if rt.IsNativeFork(r.Kind) && !dormantFork {
		if err := setForkPlacementStorage(ctx, tx, prior.CurrentBinding, route, count, req); err != nil {
			return nil, err
		}
	}
	if r.Kind == "start" && prior.CurrentBinding.PowerState == PowerStopped {
		digest, bytes, err := pinnedLaunchStorage(ctx, tx, prior, route)
		if err != nil {
			return nil, err
		}
		req.ArtifactDigest, req.Resources.StorageBytes = digest, bytes
		req.Headroom = placement.Resources{MemoryMiB: 128, StorageBytes: 64 << 20}
	}
	if r.Kind == rt.Wake {
		// Explicit standby wake retains the same resident execution. The
		// access path reserves separately for hibernate Restore and launch.
		req.Resources = placement.Resources{HeavySlots: req.Resources.HeavySlots}
	}
	return req, nil
}

func ownerPlacement(spec json.RawMessage, route rt.BundleRoute, worker, capability string, count int64, heavy bool) (*placement.Request, error) {
	var source struct {
		Resources struct {
			CPUs   uint8  `json:"cpu_count"`
			Memory uint32 `json:"memory_mib"`
		}
	}
	if err := json.Unmarshal(spec, &source); err != nil {
		return nil, err
	}
	if count < 1 || count > 1024 || source.Resources.CPUs == 0 || source.Resources.Memory == 0 {
		return nil, fmt.Errorf("%w: source resources are required for Worker admission", ErrInvalid)
	}
	resources := placement.Resources{
		VCPUs:     int64(source.Resources.CPUs) * count,
		MemoryMiB: int64(source.Resources.Memory) * count,
	}
	if heavy {
		resources.HeavySlots = 1
	}
	return &placement.Request{Mode: placement.Pinned, WorkerID: worker, OwnerWorkerID: worker,
		RuntimeInstanceID: route.InstanceID, BundleID: route.BundleID, Capabilities: []string{capability},
		Resources: resources}, nil
}

func reserveForkRetry(ctx context.Context, tx *sql.Tx, op Operation) error {
	last, err := readPlacementReservation(ctx, tx, op.ID)
	if errors.Is(err, ErrNotFound) {
		worker := op.WorkerID
		if worker == "" {
			worker = "local-worker"
		}
		if err := checkWorkerEntrance(ctx, tx, worker, "fork_retry"); err != nil {
			return err
		}
		managed, err := placementWorkerManaged(ctx, tx, worker)
		if err != nil || !managed {
			return err
		}
		return placementEvidenceMissing(op.BundleRoute(), "fork_retry_admission_evidence_unavailable")
	}
	if err != nil {
		return err
	}
	control, err := readControl(ctx, tx)
	if err != nil {
		return err
	}
	if err := checkWritable(ctx, tx); err != nil {
		return err
	}
	if control.ControlEpoch != op.ControlEpoch {
		return ErrControlEpoch
	}
	if oneOf(last.Phase, placement.DispatchStarted, placement.Unknown, placement.Admitted, placement.Reserved) {
		return fmt.Errorf("%w: prior Worker reservation has not reconciled", ErrOperationState)
	}
	route, err := loadRuntimeRoute(ctx, tx, last.RuntimeInstanceID)
	if err != nil {
		return err
	}
	if route.WorkerID != last.WorkerID || route.BundleID != last.BundleID {
		return ErrGeneration
	}
	var count, nativeAttempt int64
	for _, child := range op.Children {
		if child.State == "quarantined" && child.ErrorCode == "NATIVE_CHILD_ABORTED" {
			count++
			nativeAttempt = max(nativeAttempt, child.Attempt+1)
		}
	}
	first, err := scanPlacementReservation(tx.QueryRowContext(ctx, `SELECT `+reservationFields+
		` FROM placement_reservations WHERE operation_id=? AND attempt=1`, op.ID))
	if err != nil {
		return err
	}
	total := int64(len(op.Children))
	if total < 1 || count < 1 || count > total || first.WorkerID != route.Owner() || first.RuntimeInstanceID != route.InstanceID ||
		first.BundleID != route.BundleID || first.Resources.StorageBytes <= 0 || first.Resources.StorageBytes%total != 0 ||
		first.Resources.VCPUs <= 0 || first.Resources.VCPUs%total != 0 ||
		first.Resources.MemoryMiB <= 0 || first.Resources.MemoryMiB%total != 0 {
		return placementEvidenceMissing(route, "fork_retry_admission_evidence_unavailable")
	}
	req := placement.Request{Mode: placement.Pinned, WorkerID: route.Owner(), OwnerWorkerID: route.Owner(),
		RuntimeInstanceID: route.InstanceID, BundleID: route.BundleID, Capabilities: []string{rt.FullStateOperationCapability(op.Kind)},
		Resources: placement.Resources{VCPUs: first.Resources.VCPUs / total * count,
			MemoryMiB: first.Resources.MemoryMiB / total * count, StorageBytes: first.Resources.StorageBytes / total * count,
			HeavySlots: first.Resources.HeavySlots}}

	selected, err := selectPlacement(ctx, tx, op.ControlEpoch, "fork_retry", req, time.Now(), nil)
	if err != nil {
		return err
	}
	return insertPlacementReservation(ctx, tx, op, selected.BundleRoute, req, last.Attempt+1, nativeAttempt)
}

func placementWorkerManaged(ctx context.Context, q queryer, worker string) (bool, error) {
	var managed bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM worker_samples WHERE worker_id=?)
		OR EXISTS(SELECT 1 FROM worker_enrollments WHERE worker_id=?)
		OR EXISTS(SELECT 1 FROM workers WHERE id=? AND endpoint<>'')`, worker, worker, worker).Scan(&managed)
	return managed, err
}

// pinnedLaunchStorage uses the same units as native managed launch. The
// Worker reserves the nominal capacity of each writable device, even when
// its backing data is already imported or attached.
func pinnedLaunchStorage(ctx context.Context, q queryer, m Machine, route rt.BundleRoute) (string, int64, error) {
	var digest string
	var bytes int64
	err := q.QueryRowContext(ctx, `SELECT t.image_digest, a.capacity_bytes FROM templates t JOIN artifact_placements a ON a.content_digest=t.image_digest
		JOIN runtime_instances i ON i.id=a.runtime_instance_id
		WHERE t.id=? AND i.id=? AND i.worker_id=? AND i.runtime_bundle_id=?`,
		m.TemplateID, route.InstanceID, route.Owner(), route.BundleID).Scan(&digest, &bytes)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, fmt.Errorf("%w: template root capacity is unavailable on the pinned Worker", ErrConflict)
	}
	if err != nil {
		return "", 0, err
	}
	rows, err := q.QueryContext(ctx, `SELECT a.id, i.worker_id, v.runtime_instance_id, v.runtime_bundle_id, v.worker_receipt_json
		FROM volume_attachments a JOIN volumes v ON v.id=a.volume_id
		JOIN runtime_instances i ON i.id=v.runtime_instance_id AND i.runtime_bundle_id=v.runtime_bundle_id
		WHERE a.machine_id=? AND a.state='reserved'`, m.ID)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, worker, instance, bundle, raw string
		if err := rows.Scan(&id, &worker, &instance, &bundle, &raw); err != nil {
			return "", 0, err
		}
		if worker != route.Owner() || instance != route.InstanceID || bundle != route.BundleID {
			return "", 0, fmt.Errorf("%w: writable device must belong to the pinned Worker route", ErrConflict)
		}
		var volume rt.VolumeObservation
		if err := json.Unmarshal([]byte(raw), &volume); err != nil {
			return "", 0, err
		}
		index := slices.IndexFunc(volume.Attachments, func(a rt.VolumeAttachment) bool { return a.ID == id })
		if index < 0 {
			return "", 0, fmt.Errorf("%w: volume has no current attachment receipt", ErrConflict)
		}
		switch volume.Attachments[index].Mode {
		case "ro":
		case "rw":
			if volume.CapacityBytes <= 0 || bytes > math.MaxInt64-volume.CapacityBytes {
				return "", 0, fmt.Errorf("%w: invalid writable volume capacity", ErrConflict)
			}
			bytes += volume.CapacityBytes
		default:
			return "", 0, fmt.Errorf("%w: invalid volume attachment mode", ErrConflict)
		}
	}
	return digest, bytes, rows.Err()
}
