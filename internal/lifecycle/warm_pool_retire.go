package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

const (
	// Accepted user operation IDs have the op_ prefix. These markers only
	// occur in the private warm slot table.
	warmSlotDraining = "@draining"
	warmSlotRetired  = "@retired"
	warmCreateStage  = "warm_claim"
)

type warmSlot struct {
	network                                            *rt.LaunchNetwork // desired network of an active profile
	name, routeJSON, launchJSON, claim, ready, guestID string
	childJSON                                          sql.NullString
	expired                                            bool
}

func (e *Engine) warmSlots(ctx context.Context) (map[string]warmSlot, error) {
	return readWarmSlots(ctx, e.DB.ReadDB())
}

func readWarmSlots(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (map[string]warmSlot, error) {
	rows, err := db.QueryContext(ctx, `SELECT name,route_json,launch_json,claimed_operation,guest_machine_id,
		CASE WHEN json_extract(child_fork,'$.ready.observation.execution.incarnation_id')=ready_incarnation THEN ready_incarnation ELSE '' END,
		child_fork, COALESCE(preparation_started_ms BETWEEN 1 AND (unixepoch()-300)*1000,0) FROM warm_pool_slots`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	slots := make(map[string]warmSlot)
	for rows.Next() {
		var slot warmSlot
		if err := rows.Scan(&slot.name, &slot.routeJSON, &slot.launchJSON, &slot.claim, &slot.guestID,
			&slot.ready, &slot.childJSON, &slot.expired); err != nil {
			return nil, err
		}
		slots[slot.name] = slot
	}
	return slots, rows.Err()
}

// Match the profile using the topology recorded at launch. Its current default
// may have changed or its node may be offline when the operator requests a drain.
func (e *Engine) warmSlotMatchesProfile(slot warmSlot, installation string, profile config.WarmPoolProfile, route rt.BundleRoute, image string) bool {
	var launch rt.LaunchSubmission
	if json.Unmarshal([]byte(slot.launchJSON), &launch) != nil {
		return false
	}
	prefix := e.WarmPoolPrefix(installation, profile, route, image, launch.Parameters.Network)
	return slot.name == prefix || strings.HasPrefix(slot.name, prefix+"-")
}

// A retired instance name is tombstoned by the Worker.
func warmGoldenSlotName(slots map[string]warmSlot, base string) string {
	name := base
	for generation := 1; slots[name].claim == warmSlotRetired || slots[name].claim == warmSlotDraining; generation++ {
		name = base + "-" + strconv.Itoa(generation)
	}
	return name
}

type warmPoolRetry struct {
	step  int
	after time.Time
}

func (retry *warmPoolRetry) failed(now time.Time) time.Duration {
	delays := [...]time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute}
	delay := delays[retry.step]
	retry.step = min(retry.step+1, len(delays)-1)
	retry.after = now.Add(delay)
	return delay
}

func (e *Engine) maintainWarmPool(ctx context.Context) error {
	ctl, err := e.DB.Control(ctx)
	if err != nil || ctl.Maintenance {
		return err
	}
	slots, err := e.warmSlots(ctx)
	if err != nil {
		return err
	}
	// Resolve every desired profile before retiring anything.
	active := make(map[string]func(context.Context) error)
	var failures error
	profiles, _, err := e.WarmPoolTargets(ctx, e.DB.ReadDB())
	if err != nil {
		return err
	}
	for _, target := range profiles {
		profile := target.WarmPoolProfile
		paused, err := e.IsWarmPoolPaused(ctx, e.DB.ReadDB(), profile)
		if err != nil {
			return err
		}
		if target.TargetReady == 0 || paused {
			continue
		}
		template, err := e.DB.GetTemplate(ctx, profile.TemplateID)
		if err != nil {
			return err
		}
		route, err := e.DB.GetRuntimeRoute(ctx, profile.RuntimeInstanceID)
		if err != nil {
			return err
		}
		network, err := e.WarmPoolNetwork(ctx, e.DB.ReadDB(), route, profile.TemplateID)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("resolve warm network on %s: %w", route.InstanceID, err))
			for _, slot := range slots {
				if slot.claim == "" && e.warmSlotMatchesProfile(slot, ctl.InstallationID, profile, route, template.ImageDigest) {
					// Keep the private instance until the desired topology is known.
					// Its old witness cannot stay claimable while checks are suspended.
					active[slot.name] = func(call context.Context) error {
						if slot.ready == "" {
							return nil
						}
						_, err := e.DB.DB().ExecContext(call, `UPDATE warm_pool_slots SET ready_incarnation=''
							WHERE name=? AND child_fork=? AND claimed_operation=''`, slot.name, slot.childJSON.String)
						return err
					}
				}
			}
			continue
		}
		if !eligibleWarmNetwork(network) {
			continue
		}
		prefix := e.WarmPoolPrefix(ctl.InstallationID, profile, route, template.ImageDigest, network)
		for i := 0; i < target.TargetReady; i++ {
			name := warmGoldenSlotName(slots, warmSlotBase(prefix, i))
			slot := slots[name]
			slot.name, slot.network = name, network
			active[name] = func(call context.Context) error {
				value, _ := e.warmPoolRetries.LoadOrStore(profile, &warmPoolRetry{})
				retry := value.(*warmPoolRetry)
				// Keep checking published witnesses while replacement launches cool down.
				if slot.ready == "" && time.Now().Before(retry.after) {
					return nil
				}
				var err error
				if slot.expired && slot.ready == "" && slot.claim == "" {
					err = errors.Join(errors.New("warm slot preparation timed out"), e.drainWarmSlot(call, slot))
				} else {
					err = e.warmGolden(call, slot, profile, template, route)
				}
				if now := time.Now(); err != nil && ctx.Err() == nil && !now.Before(retry.after) {
					delay := retry.failed(now)
					slog.Warn("warm pool preparation failed", "slot", name, "template", profile.TemplateID,
						"runtime", profile.RuntimeInstanceID, "error", err, "retry_after", delay)
				}
				return nil
			}
		}
	}
	run := func(timeout time.Duration, action func(context.Context) error) {
		if len(e.warmPoolWake) > 0 {
			return
		} // Replan pending work after a profile change.
		current, err := e.DB.Control(ctx)
		if err == nil && !current.Maintenance && current.ControlEpoch == ctl.ControlEpoch {
			call, cancel := context.WithTimeout(ctx, timeout)
			err = action(call)
			cancel()
		}
		failures = errors.Join(failures, err)
	}
	for _, slot := range slots {
		if slot.claim != warmSlotRetired && (active[slot.name] == nil || slot.claim == warmSlotDraining) {
			run(3*time.Second, func(ctx context.Context) error {
				if err := e.drainWarmSlot(ctx, slot); err != nil {
					return fmt.Errorf("drain %s: %w", slot.name, err)
				}
				return nil
			})
			delete(active, slot.name)
		}
	}
	for _, prepare := range active {
		run(90*time.Second, prepare)
	}
	return failures
}

func (slot warmSlot) originalLaunch() (rt.BundleRoute, rt.LaunchSubmission, error) {
	var route rt.BundleRoute
	var launch rt.LaunchSubmission
	if err := errors.Join(json.Unmarshal([]byte(slot.routeJSON), &route), json.Unmarshal([]byte(slot.launchJSON), &launch)); err != nil {
		return route, launch, err
	}
	if !goldenSlotName.MatchString(slot.name) || !strings.HasPrefix(launch.OperationID, "warm_") ||
		launch.Kind != rt.Launch || launch.RequestDigest != launchDigest(launch) ||
		launch.Parameters.Name != slot.name || launch.Parameters.BootProfile != rt.SystemBootProfile ||
		!eligibleWarmNetwork(launch.Parameters.Network) || len(launch.Parameters.Disks) != 1 {
		return route, launch, registry.ErrStaleObservation
	}
	return route, launch, nil
}

var goldenSlotName = regexp.MustCompile(`^dfwarm-[0-9a-f]{24}(-slot[1-7])?(-[1-9][0-9]*)?$`)

func (e *Engine) drainWarmSlot(ctx context.Context, slot warmSlot) error {
	route, launch, err := slot.originalLaunch()
	if err != nil {
		return err
	}
	// Serialize with a user Create claiming this private source. An unknown or
	// active operation retains its claim. Never act on a public Worker binding,
	// including one retained only for history.
	var childJSON sql.NullString
	err = e.DB.DB().QueryRowContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=?,ready_incarnation=''
		WHERE name=? AND claimed_operation IN ('',?)
		AND NOT EXISTS(SELECT 1 FROM runtime_bindings b
			WHERE (b.runtime_instance_id=? AND b.runtime_name=warm_pool_slots.name)
				OR (b.worker_id=? AND b.runtime_instance_object_id=?)) RETURNING child_fork`,
		warmSlotDraining, slot.name, warmSlotDraining,
		route.InstanceID, route.Owner(), launch.Expected.InstanceID).Scan(&childJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	binding := warmBinding(route, slot.name)
	adapter, err := e.ForBinding(binding)
	if err != nil {
		return err
	}
	launcher, ok := adapter.(rt.NativeLauncher)
	if !ok {
		return rt.ErrUnsupported
	}
	live, settled, err := warmLaunchReceipt(ctx, launcher, binding.RuntimeBundleID, launch, false)
	if err != nil || !settled {
		return err
	}
	finalized, err := retireWarmBinding(ctx, binding, launcher, adapter, launch.OperationID, launch.Expected, live)
	if err != nil || !finalized {
		return err
	}
	// Retiring the source first fences a Fork submission whose reply was lost.
	if childJSON.Valid {
		var child warmChild
		if err := json.Unmarshal([]byte(childJSON.String), &child); err != nil {
			return err
		}
		slot.childJSON = childJSON
		// Re-read on the next pass. Only a confirmed retirement clears child_fork.
		return e.releaseWarmChild(ctx, slot, binding, launcher, adapter, child, true)
	}
	if e.Config.StateDir != "" {
		// The exact private name is verified above. Any failure leaves the
		// drain marker so removal can be retried with the Worker receipt.
		key := filepath.Join(e.Config.StateDir, "secrets", "ssh", slot.name)
		if err := os.Remove(key); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=?,child_fork=NULL
		WHERE name=? AND claimed_operation=?`, warmSlotRetired, slot.name, warmSlotDraining)
	return err
}

// A fork lookup includes live evidence on some Serve versions and returns
// E_STALE_EXECUTION once the child exits. Save the terminal identity before
// stopping it. Pre-upgrade ready slots already contain the same checked witness.
func (e *Engine) releaseWarmChild(ctx context.Context, slot warmSlot, b registry.Binding, launcher rt.NativeLauncher, adapter rt.Adapter, child warmChild, draining bool) error {
	if len(child.Fork.Parameters.Children) != 1 || child.Fork.Kind != rt.IndependentFork || child.Fork.RequestDigest != nativeForkDigest(child.Fork) || child.Target.InstanceID == "" || child.Target.IncarnationID != nil || child.Target.ExecutionEpoch != 0 {
		return registry.ErrStaleObservation
	}
	name := child.Fork.Parameters.Children[0]
	if !strings.HasPrefix(child.Fork.OperationID, "warm_") || name != "dfwchild-"+strings.TrimPrefix(child.Fork.OperationID, "warm_") {
		return registry.ErrStaleObservation
	}
	b.RuntimeName = name
	var public bool
	err := e.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runtime_bindings WHERE
        (runtime_instance_id=? AND runtime_name=?) OR (worker_id=? AND runtime_instance_object_id=?))`, b.RuntimeInstanceID, name, b.WorkerID, child.Target.InstanceID).Scan(&public)
	if err != nil {
		return err
	}
	if public {
		return registry.ErrStaleObservation
	}
	target := child.Retirement
	if target == nil && child.Ready != nil {
		w := child.Ready
		ref := w.Observation.Execution
		if ref.BundleDigest != b.RuntimeBundleID || ref.RouteID != "deep" || ref.LastOperationID != w.OperationID || w.Ordinal != 0 {
			return registry.ErrStaleObservation
		}
		target = &rt.ForkChildReceipt{Name: name, InstanceID: ref.InstanceID, IncarnationID: &ref.IncarnationID, ExecutionEpoch: ref.ExecutionEpoch, OperationID: w.OperationID, Phase: "COMPLETED"}
	}
	if target == nil {
		receipt, err := child.reconcile(ctx, adapter, b.RuntimeBundleID, false)
		var fault *rt.Error
		stale := errors.As(err, &fault) && fault.NativeCode == "E_STALE_EXECUTION"
		if err != nil && !(draining && stale) || receipt.Phase == "NEW" {
			return err
		}
		if receipt.Phase != "" {
			child.Retirement = &receipt.Fork.Children[0]
			child.Discard = true
			_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=? WHERE name=? AND child_fork=?`, string(JSON(child)), slot.name, slot.childJSON.String)
			return err
		}
		if !draining {
			return registry.ErrStaleObservation
		}
		return e.retireVacantWarmChild(ctx, slot, b, launcher, adapter, child)
	}
	done, err := child.retireTarget(ctx, b, launcher, adapter, *target)
	if err != nil || !done {
		return err
	}
	return e.clearWarmChild(ctx, slot)
}

func (e *Engine) retireVacantWarmChild(ctx context.Context, slot warmSlot, b registry.Binding, launcher rt.NativeLauncher, adapter rt.Adapter, child warmChild) error {
	// The source is fenced. No further fork can populate this private name.
	// A stale aggregate alone cannot prove the child exited. Retire only a
	// vacant binding at the reserved epoch or its single first launch.
	expected := child.Target
	original := child.Fork.OperationID + "-vacant"
	prior, queryErr := launcher.QueryOperation(ctx, original+"-drain-retire")
	if queryErr == nil {
		expected.ExecutionEpoch = prior.ExpectedExecutionEpoch
	} else if launchReceiptMissing(queryErr) {
		actual, err := launcher.DiscoverLaunchBinding(ctx, b.RuntimeName)
		if err != nil {
			return err
		}
		if actual.InstanceID != expected.InstanceID || actual.IncarnationID != nil {
			return registry.ErrStaleObservation
		}
		expected.ExecutionEpoch = actual.ExecutionEpoch
	} else {
		return queryErr
	}
	if expected.ExecutionEpoch != 0 && expected.ExecutionEpoch != 1 {
		return registry.ErrStaleObservation
	}
	done, err := retireWarmBinding(ctx, b, launcher, adapter, original, expected, rt.ExecutionRef{})
	if err != nil || !done {
		return err
	}
	return e.clearWarmChild(ctx, slot)
}

func (e *Engine) clearWarmChild(ctx context.Context, slot warmSlot) error {
	_, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=NULL, ready_incarnation='',preparation_started_ms=unixepoch()*1000 WHERE name=? AND child_fork=?`, slot.name, slot.childJSON.String)
	return err
}

func warmLaunchReceipt(ctx context.Context, launcher rt.NativeLauncher, bundle string, launch rt.LaunchSubmission, submit bool) (rt.ExecutionRef, bool, error) {
	var none rt.ExecutionRef
	r, err := launcher.QueryOperation(ctx, launch.OperationID)
	if launchReceiptMissing(err) {
		if !submit {
			return none, true, nil
		}
		r, err = launcher.SubmitLaunch(ctx, launch)
	}
	if err != nil {
		return none, false, err
	}
	if r.Revision <= 0 || !checkedLaunchReceipt(r, launch, bundle) {
		return none, false, registry.ErrStaleObservation
	}
	if r.Phase == "COMPLETED" {
		return *r.Execution, true, nil
	}
	return none, r.Phase != "NEW", nil
}

func (child warmChild) retire(ctx context.Context, b registry.Binding, launcher rt.NativeLauncher, adapter rt.Adapter, receipt rt.OperationReceipt) (bool, error) {
	if receipt.Phase == "" {
		return true, nil
	}
	target := receipt.Fork.Children[0]
	b.RuntimeName = target.Name
	return child.retireTarget(ctx, b, launcher, adapter, target)
}

func (child warmChild) retireTarget(ctx context.Context, b registry.Binding, launcher rt.NativeLauncher, adapter rt.Adapter, target rt.ForkChildReceipt) (bool, error) {
	if target.Name != b.RuntimeName || target.InstanceID != child.Target.InstanceID || target.HasProductVolumes || target.OperationID == "" {
		return false, registry.ErrStaleObservation
	}
	var ref rt.ExecutionRef
	switch target.Phase {
	case "COMPLETED":
		if target.IncarnationID == nil || *target.IncarnationID == "" || target.ExecutionEpoch != child.Target.ExecutionEpoch+1 {
			return false, registry.ErrStaleObservation
		}
		ref = rt.ExecutionRef{InstanceID: target.InstanceID, IncarnationID: *target.IncarnationID, ExecutionEpoch: target.ExecutionEpoch}
	case "ABORTED":
	default:
		return false, registry.ErrStaleObservation
	}
	return retireWarmBinding(ctx, b, launcher, adapter, target.OperationID, child.Target, ref)
}

func retireWarmBinding(ctx context.Context, binding registry.Binding, launcher rt.NativeLauncher, adapter rt.Adapter,
	original string, empty rt.LaunchBinding, live rt.ExecutionRef) (bool, error) {
	if live.IncarnationID != "" {
		empty.ExecutionEpoch = live.ExecutionEpoch
	}
	binding.RuntimeInstanceObjectID = empty.InstanceID
	id := original + "-drain-retire"
	expected := workerclient.Execution{InstanceID: empty.InstanceID, Epoch: empty.ExecutionEpoch}
	intent, err := retirementIntent(id, expected, binding.RuntimeName)
	if err != nil {
		return false, err
	}
	receipt, err := launcher.QueryOperation(ctx, id)
	if launchReceiptMissing(err) {
		actual, discoverErr := launcher.DiscoverLaunchBinding(ctx, binding.RuntimeName)
		if discoverErr != nil {
			return false, discoverErr
		}
		if actual.InstanceID != empty.InstanceID || actual.ExecutionEpoch != empty.ExecutionEpoch {
			return false, registry.ErrStaleObservation
		}
		if actual.IncarnationID != nil {
			if live.IncarnationID == "" || *actual.IncarnationID != live.IncarnationID {
				return false, registry.ErrStaleObservation
			}
			return false, drainWarmLive(ctx, launcher, original, binding.RuntimeBundleID, live)
		}
		client, ok := PolicyClient(adapter, binding)
		if !ok {
			return false, rt.ErrUnsupported
		}
		receipt, err = intent.submit(ctx, client, id, binding.RuntimeName)
	}
	if err != nil {
		return false, err
	}
	if receipt.Revision <= 0 || !intent.accepts(receipt, id, binding.RuntimeBundleID) {
		return false, registry.ErrStaleObservation
	}
	return receipt.Phase == "COMPLETED", nil
}

func drainWarmLive(ctx context.Context, launcher rt.NativeLauncher, original, bundle string, live rt.ExecutionRef) error {
	inventory, err := launcher.NativeInventory(ctx, live)
	if err != nil {
		return err
	}
	if inventory.Execution.ExecutionRef != live || inventory.Execution.LastOperationID != original {
		return registry.ErrStaleObservation
	}
	kind := "stop"
	if inventory.Inventory.SourceDisposition == "STANDBY" {
		// The manual Worker Stop contract requires RUNNING. Only an exact
		// private standby may be woken as part of this drain.
		kind = rt.Wake
	} else if inventory.Inventory.SourceDisposition != "RUNNING" || !inventory.Inventory.StopBarrier {
		return rt.ErrUnsupported
	}
	// Replay the same operation unless the Worker proves the original attempt
	// aborted with the same stable disposition. Submit at most one new attempt per pass.
	for attempt := 0; ctx.Err() == nil; attempt++ {
		id := original + "-drain-" + kind + "-" + strconv.Itoa(attempt)
		in := rt.NativeSubmission{OperationID: id, Kind: kind, Expected: live}
		in.RequestDigest = sha256JSON(in)
		receipt, err := launcher.QueryOperation(ctx, id)
		if launchReceiptMissing(err) {
			_, err = reconcilePrivatePower(ctx, launcher, in, bundle)
			return err
		}
		if err != nil {
			return err
		}
		if checkedPowerReceipt(receipt, in, bundle) != nil || receipt.Native.Mode != "managed" {
			return registry.ErrStaleObservation
		}
		if receipt.Phase != "ABORTED" {
			return nil
		}
	}
	return ctx.Err()
}

// DrainBundleWarmSlots runs with platformd offline and the original Worker
// available. Each pass uses the persisted stop/retirement receipts, including
// partially prepared children, until every old private name is tombstoned.
func (e *Engine) DrainBundleWarmSlots(ctx context.Context, route rt.BundleRoute) error {
	for {
		slots, err := e.warmSlots(ctx)
		if err != nil {
			return err
		}
		pending := false
		var lastErr error
		for _, slot := range slots {
			if slot.claim == warmSlotRetired {
				continue
			}
			var owner rt.BundleRoute
			if err := json.Unmarshal([]byte(slot.routeJSON), &owner); err != nil {
				return err
			}
			if owner.InstanceID != route.InstanceID {
				continue
			}
			if owner.Key() != route.Key() || owner.LocalID() != route.LocalID() || (slot.claim != "" && slot.claim != warmSlotDraining) {
				return fmt.Errorf("resolve warm slot %s ownership before upgrading", slot.name)
			}
			pending = true
			if err := e.drainWarmSlot(ctx, slot); err != nil {
				// Wake, Stop and Retire can each commit while Serve is
				// replying. Re-read both receipts and inventory on the next
				// pass. Every attempt still checks the exact private identity.
				lastErr = fmt.Errorf("drain warm slot %s: %w", slot.name, err)
			}
		}
		if !pending {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), lastErr)
		case <-time.After(250 * time.Millisecond):
		}
	}
}
