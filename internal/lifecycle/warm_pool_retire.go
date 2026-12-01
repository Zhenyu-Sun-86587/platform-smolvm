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

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

const (
	// Accepted user operation IDs have the op_ prefix. These markers only
	// occur in the private warm slot table.
	warmSlotDraining = "@draining"
	warmSlotRetired  = "@retired"
)

type warmDrainSlot struct {
	name, routeJSON, launchJSON, claim string
}

// A completed Worker retirement permanently seals the old instance name.
// Walk the retired names so re-enabling the same profile gets a new slot.
func (e *Engine) warmGoldenSlotName(ctx context.Context, base string) (string, error) {
	var name string
	err := e.DB.ReadDB().QueryRowContext(ctx, `WITH RECURSIVE slots(n,name) AS (
		VALUES(0,?1) UNION ALL SELECT n+1,?1||'-'||(n+1) FROM slots
		WHERE EXISTS (SELECT 1 FROM warm_pool_slots WHERE name=slots.name AND claimed_operation=?2))
		SELECT name FROM slots ORDER BY n DESC LIMIT 1`, base, warmSlotRetired).Scan(&name)
	return name, err
}

// maintainWarmPool has no dependency on a public machine, binding, or operation
// row. If any active profile cannot be classified, preserve all private slots.
func (e *Engine) maintainWarmPool(ctx context.Context) error {
	ctl, err := e.DB.Control(ctx)
	if err != nil || ctl.Maintenance {
		return err
	}
	if _, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=''
		WHERE claimed_operation IN (SELECT id FROM operations WHERE kind='create'
		AND state IN ('succeeded','failed','cancelled') AND effect IN ('none','applied'))`); err != nil {
		return err
	}
	// Resolve every desired profile before retiring anything. Drain obsolete
	// inventory first so it cannot compete with replacements for admission.
	active := make(map[string]func(context.Context) error)
	for _, profile := range e.Config.WarmPool {
		template, err := e.DB.GetTemplate(ctx, profile.TemplateID)
		if err != nil {
			return err
		}
		route, err := e.DB.GetRuntimeRoute(ctx, profile.RuntimeInstanceID)
		if err != nil {
			return err
		}
		name, err := e.warmGoldenSlotName(ctx, warmName(ctl.InstallationID, profile, route, template.ImageDigest))
		if err != nil {
			return err
		}
		active[name] = func(ctx context.Context) error {
			return e.warmGolden(ctx, ctl.InstallationID, name, profile, template, route)
		}
	}
	rows, err := e.DB.ReadDB().QueryContext(ctx, `SELECT name,route_json,launch_json,claimed_operation FROM warm_pool_slots WHERE claimed_operation<>?`, warmSlotRetired)
	if err != nil {
		return err
	}
	var drains []warmDrainSlot
	defer rows.Close()
	for rows.Next() {
		var slot warmDrainSlot
		if err := rows.Scan(&slot.name, &slot.routeJSON, &slot.launchJSON, &slot.claim); err != nil {
			return err
		}
		if active[slot.name] == nil || slot.claim == warmSlotDraining {
			drains = append(drains, slot)
			delete(active, slot.name)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var failures error
	run := func(timeout time.Duration, action func(context.Context) error) {
		current, err := e.DB.Control(ctx)
		if err == nil && !current.Maintenance && current.ControlEpoch == ctl.ControlEpoch {
			call, cancel := context.WithTimeout(ctx, timeout)
			err = action(call)
			cancel()
		}
		failures = errors.Join(failures, err)
	}
	for _, slot := range drains {
		run(3*time.Second, func(ctx context.Context) error { return e.drainWarmSlot(ctx, slot) })
	}
	for _, prepare := range active {
		run(90*time.Second, prepare)
	}
	return failures
}

func (slot warmDrainSlot) originalLaunch() (rt.BundleRoute, rt.LaunchSubmission, error) {
	var route rt.BundleRoute
	var launch rt.LaunchSubmission
	if err := json.Unmarshal([]byte(slot.routeJSON), &route); err != nil {
		return route, launch, err
	}
	if err := json.Unmarshal([]byte(slot.launchJSON), &launch); err != nil {
		return route, launch, err
	}
	if !goldenSlotName.MatchString(slot.name) || !strings.HasPrefix(launch.OperationID, "warm_") ||
		!nodeproto.ValidID(launch.OperationID+"-drain-retire") || !nodeproto.ValidID(launch.Expected.InstanceID) ||
		launch.Kind != rt.Launch || launch.RequestDigest != launchDigest(launch) || launch.Expected.IncarnationID != nil ||
		launch.Parameters.Name != slot.name || launch.Parameters.BootProfile != rt.SystemBootProfile || launch.Parameters.Network != nil ||
		len(launch.Parameters.Disks) != 1 || launch.Parameters.Disks[0].Role != "root" || launch.Parameters.Disks[0].ReadOnly {
		return route, launch, registry.ErrStaleObservation
	}
	return route, launch, nil
}

var goldenSlotName = regexp.MustCompile(`^dfwarm-[0-9a-f]{24}(-[1-9][0-9]*)?$`)

func (e *Engine) drainWarmSlot(ctx context.Context, slot warmDrainSlot) error {
	route, launch, err := slot.originalLaunch()
	if err != nil {
		return err
	}
	// Serialize with a user Create claiming this private source. An unknown or
	// active operation retains its claim. Never act on a public Worker binding,
	// including one retained only for history.
	var childJSON sql.NullString
	err = e.DB.DB().QueryRowContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=?,ready_incarnation=''
		WHERE name=? AND route_json=? AND launch_json=? AND (claimed_operation IN ('',?) OR EXISTS(
			SELECT 1 FROM operations o WHERE o.id=warm_pool_slots.claimed_operation
				AND o.kind='create' AND o.state IN ('succeeded','failed','cancelled') AND o.effect IN ('none','applied')))
		AND NOT EXISTS(SELECT 1 FROM runtime_bindings b
			WHERE (b.runtime_instance_id=? AND b.runtime_name=warm_pool_slots.name)
				OR (b.worker_id=? AND b.runtime_instance_object_id=?)) RETURNING child_fork`,
		warmSlotDraining, slot.name, slot.routeJSON, slot.launchJSON, warmSlotDraining,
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
	if childJSON.Valid {
		var child warmChild
		if err := json.Unmarshal([]byte(childJSON.String), &child); err != nil {
			return err
		}
		control, ok := adapter.(rt.NativeForkControl)
		if !ok {
			return rt.ErrUnsupported
		}
		receipt, target, ref, err := warmChildExecution(ctx, control, route.BundleID, child, false)
		if err != nil || receipt.Phase == "NEW" {
			return err
		}
		if receipt.Phase != "" {
			b := warmBinding(route, target.Name)
			finalized, err := retireWarmBinding(ctx, b, launcher, adapter, target.OperationID, child.Target, ref)
			if err != nil || !finalized {
				return err
			}
		}
	}
	finalized, err := retireWarmExecution(ctx, binding, launch, launcher, adapter)
	if err != nil || !finalized {
		return err
	}
	if e.Config.StateDir != "" {
		// The exact private name is verified above. Any failure leaves the
		// drain marker so removal can be retried with the Worker receipt.
		key := filepath.Join(e.Config.StateDir, "secrets", "ssh", slot.name)
		if err := os.Remove(key); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=?,child_fork=NULL WHERE name=? AND route_json=?
		AND launch_json=? AND claimed_operation=?`, warmSlotRetired, slot.name, slot.routeJSON, slot.launchJSON, warmSlotDraining)
	return err
}

func retireWarmExecution(ctx context.Context, binding registry.Binding, launch rt.LaunchSubmission,
	launcher rt.NativeLauncher, adapter rt.Adapter) (bool, error) {
	launchProof, err := launcher.QueryOperation(ctx, launch.OperationID)
	var live rt.ExecutionRef
	if err == nil {
		live, err = warmLaunchExecution(launchProof, binding.RuntimeBundleID, launch)
	} else if launchReceiptMissing(err) {
		err = nil
	}
	if err != nil || launchProof.Phase == "NEW" {
		return false, err
	}
	return retireWarmBinding(ctx, binding, launcher, adapter, launch.OperationID, launch.Expected, live)
}

func warmLaunchExecution(r rt.OperationReceipt, bundle string, launch rt.LaunchSubmission) (rt.ExecutionRef, error) {
	var none rt.ExecutionRef
	empty := launch.Expected
	if r.Revision > 0 && receiptMatches(r, launch.OperationID, rt.Launch, launch.RequestDigest, bundle, empty.InstanceID, empty.ExecutionEpoch, nil) {
		switch r.Phase {
		case "NEW":
			return none, nil
		case "ABORTED":
			if r.Decision == "ABORT" && r.Execution == nil {
				return none, nil
			}
		case "COMPLETED":
			if r.Decision == "NONE" && r.Execution != nil && r.Execution.IncarnationID != "" &&
				r.Execution.InstanceID == empty.InstanceID && r.Execution.ExecutionEpoch == empty.ExecutionEpoch+1 {
				return *r.Execution, nil
			}
		}
	}
	return none, registry.ErrStaleObservation
}

func retireWarmBinding(ctx context.Context, binding registry.Binding, launcher rt.NativeLauncher, adapter rt.Adapter,
	original string, empty rt.LaunchBinding, live rt.ExecutionRef) (bool, error) {
	if live.IncarnationID != "" {
		empty.ExecutionEpoch = live.ExecutionEpoch
	}
	binding.RuntimeInstanceObjectID = empty.InstanceID
	id := original + "-drain-retire"
	expected := workerclient.Execution{InstanceID: empty.InstanceID, Epoch: empty.ExecutionEpoch}
	args := map[string]string{"name": binding.RuntimeName}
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
		// The Worker requires an unrestorable empty binding at this epoch and
		// checks the original System launch, native Stop, and resource fences.
		// For an unused slot it creates a tombstone before a delayed launch.
		err = client.Lifecycle(ctx, retireInstanceMethod, id, expected, args, &receipt)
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
	if inventory.Execution.ExecutionRef != live || inventory.Execution.Phase != "registered" ||
		inventory.Execution.RouteID != "deep" || inventory.Execution.BundleDigest != bundle ||
		inventory.Execution.LastOperationID != original {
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
		receipt, err := launcher.QueryOperation(ctx, id)
		if launchReceiptMissing(err) {
			receipt, err = launcher.SubmitNative(ctx, in)
		}
		if err != nil {
			return err
		}
		if checkedPowerReceipt(receipt, in, bundle) != nil || receipt.Revision <= 0 || receipt.Native.Mode != "managed" ||
			(receipt.Phase == "NEW" && receipt.Decision != "NONE") {
			return registry.ErrStaleObservation
		}
		if receipt.Phase != "ABORTED" {
			return nil
		}
	}
	return fmt.Errorf("%w: private golden drain %s exhausted its confirmed attempts", rt.ErrUnavailable, kind)
}
