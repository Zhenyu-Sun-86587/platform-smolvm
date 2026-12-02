package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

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
	name, routeJSON, launchJSON, claim, ready, guestID string
	childJSON                                          sql.NullString
}

func (e *Engine) warmSlots(ctx context.Context) (map[string]warmSlot, error) {
	rows, err := e.DB.ReadDB().QueryContext(ctx, `SELECT name,route_json,launch_json,claimed_operation,guest_machine_id,
		CASE WHEN json_extract(child_fork,'$.ready.observation.execution.incarnation_id')=ready_incarnation THEN ready_incarnation ELSE '' END,
		child_fork FROM warm_pool_slots`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	slots := make(map[string]warmSlot)
	for rows.Next() {
		var slot warmSlot
		if err := rows.Scan(&slot.name, &slot.routeJSON, &slot.launchJSON, &slot.claim, &slot.guestID,
			&slot.ready, &slot.childJSON); err != nil {
			return nil, err
		}
		slots[slot.name] = slot
	}
	return slots, rows.Err()
}

// A retired instance name is tombstoned by the Worker.
func warmGoldenSlotName(slots map[string]warmSlot, base string) string {
	name := base
	for generation := 1; slots[name].claim == warmSlotRetired; generation++ {
		name = base + "-" + strconv.Itoa(generation)
	}
	return name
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
	profiles, _, err := e.WarmPoolTargets(ctx, e.DB.ReadDB())
	if err != nil {
		return err
	}
	for _, target := range profiles {
		profile := target.WarmPoolProfile
		if target.TargetReady == 0 || e.IsWarmPoolPaused(profile) {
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
		prefix := WarmPoolPrefix(ctl.InstallationID, profile, route, template.ImageDigest)
		for i := 0; i < target.TargetReady; i++ {
			name := warmGoldenSlotName(slots, warmSlotBase(prefix, i))
			slot := slots[name]
			slot.name = name
			active[name] = func(ctx context.Context) error {
				return e.warmGolden(ctx, slot, profile, template, route)
			}
		}
	}
	var failures error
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
			run(3*time.Second, func(ctx context.Context) error { return e.drainWarmSlot(ctx, slot) })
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
		launch.Parameters.Network != nil || len(launch.Parameters.Disks) != 1 {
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
		receipt, err := child.reconcile(ctx, adapter, binding.RuntimeBundleID, false)
		if err != nil || receipt.Phase == "NEW" {
			return err
		}
		finalized, err := child.retire(ctx, binding, launcher, adapter, receipt)
		if err != nil || !finalized {
			return err
		}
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
	var live rt.ExecutionRef
	if target.Phase == "COMPLETED" {
		live = rt.ExecutionRef{InstanceID: target.InstanceID, IncarnationID: *target.IncarnationID, ExecutionEpoch: target.ExecutionEpoch}
	}
	return retireWarmBinding(ctx, b, launcher, adapter, target.OperationID, child.Target, live)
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
	// aborted with the same stable disposition. Keep retry IDs bounded.
	for attempt := 0; attempt < 4; attempt++ {
		id := original + "-drain-" + kind + "-" + strconv.Itoa(attempt)
		in := rt.NativeSubmission{OperationID: id, Kind: kind, Expected: live}
		in.RequestDigest = sha256JSON(in)
		receipt, err := reconcilePrivatePower(ctx, launcher, in, bundle)
		if err != nil {
			return err
		}
		if receipt.Phase != "ABORTED" {
			return nil
		}
	}
	return fmt.Errorf("%w: private golden drain %s exhausted its confirmed attempts", rt.ErrUnavailable, kind)
}
