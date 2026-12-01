package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"sandbox-platform/internal/config"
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
	var failures error
	type slotPlan struct {
		name     string
		profile  config.WarmPoolProfile
		template registry.Template
		route    rt.BundleRoute
	}
	active := make(map[string]bool, len(e.Config.WarmPool))
	var plans []slotPlan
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
		active[name] = true
		plans = append(plans, slotPlan{name, profile, template, route})
	}
	for _, p := range plans {
		probe, cancel := context.WithTimeout(ctx, 90*time.Second)
		if err := e.warmGolden(probe, ctl.InstallationID, p.name, p.profile, p.template, p.route); err != nil {
			failures = errors.Join(failures, fmt.Errorf("prepare warm slot %s: %w", p.name, err))
		}
		cancel()
	}
	rows, err := e.DB.ReadDB().QueryContext(ctx,
		`SELECT name,route_json,launch_json,claimed_operation FROM warm_pool_slots WHERE claimed_operation<>? ORDER BY name`, warmSlotRetired)
	if err != nil {
		return err
	}
	defer rows.Close()
	var slots []warmDrainSlot
	for rows.Next() {
		var slot warmDrainSlot
		if err := rows.Scan(&slot.name, &slot.routeJSON, &slot.launchJSON, &slot.claim); err != nil {
			return err
		}
		if !active[slot.name] || slot.claim == warmSlotDraining {
			slots = append(slots, slot)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	for _, slot := range slots {
		if ctx.Err() != nil {
			return errors.Join(failures, ctx.Err())
		}
		call, cancel := context.WithTimeout(ctx, 3*time.Second)
		current, err := e.DB.Control(call)
		if err == nil && (current.Maintenance || current.ControlEpoch != ctl.ControlEpoch) {
			cancel()
			return failures
		}
		if err == nil {
			err = e.drainWarmSlot(call, slot)
		}
		cancel()
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("drain warm slot %s: %w", slot.name, err))
		}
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
	if !validGoldenSlotName(slot.name) || !nodeproto.ValidID(route.Owner()) || !nodeproto.ValidID(route.InstanceID) ||
		!nodeproto.ValidID(route.LocalID()) || !nodeproto.ValidDigest(route.BundleID) ||
		!strings.HasPrefix(launch.OperationID, "warm_") || !nodeproto.ValidID(launch.OperationID+"-drain-retire") ||
		launch.Kind != rt.Launch || launch.RequestDigest != launchDigest(launch) || launch.Expected.IncarnationID != nil ||
		launch.Expected.ExecutionEpoch < 0 || !nodeproto.ValidID(launch.Expected.InstanceID) ||
		launch.Parameters.Name != slot.name || launch.Parameters.BootProfile != rt.SystemBootProfile ||
		launch.Parameters.Network != nil || len(launch.Parameters.Disks) != 1 {
		return route, launch, registry.ErrStaleObservation
	}
	root := launch.Parameters.Disks[0]
	if root.AttachmentID != slot.name+"-root" || root.DeviceID != "root" || root.Role != "root" ||
		root.GenerationID == "" || root.VolumeID != "" || root.ReadOnly {
		return route, launch, registry.ErrStaleObservation
	}
	return route, launch, nil
}

var goldenSlotName = regexp.MustCompile(`^dfwarm-[0-9a-f]{24}(-[1-9][0-9]*)?$`)

func validGoldenSlotName(name string) bool {
	if !goldenSlotName.MatchString(name) {
		return false
	}
	if len(name) > len("dfwarm-")+24 {
		_, err := strconv.Atoi(name[len("dfwarm-")+25:])
		return err == nil
	}
	return true
}

func (e *Engine) drainWarmSlot(ctx context.Context, slot warmDrainSlot) error {
	route, launch, err := slot.originalLaunch()
	if err != nil {
		return err
	}
	// Serialize with a user Create claiming this private source. An unknown or
	// active operation retains its claim. Never act on a public Worker binding,
	// including one retained only for history.
	result, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=?,ready_incarnation=''
		WHERE name=? AND route_json=? AND launch_json=? AND (claimed_operation IN ('',?) OR EXISTS(
			SELECT 1 FROM operations o WHERE o.id=warm_pool_slots.claimed_operation
				AND o.kind='create' AND o.state IN ('succeeded','failed','cancelled') AND o.effect IN ('none','applied')))
		AND NOT EXISTS(SELECT 1 FROM runtime_bindings b
			WHERE (b.runtime_instance_id=? AND b.runtime_name=warm_pool_slots.name)
				OR (b.worker_id=? AND b.runtime_instance_object_id=?))`,
		warmSlotDraining, slot.name, slot.routeJSON, slot.launchJSON, warmSlotDraining,
		route.InstanceID, route.Owner(), launch.Expected.InstanceID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return err
	}
	binding := registry.Binding{WorkerID: route.Owner(), RuntimeInstanceID: route.InstanceID, LocalInstanceID: route.LocalID(),
		RuntimeBundleID: route.BundleID, RuntimeInstanceObjectID: launch.Expected.InstanceID, RuntimeName: slot.name}
	adapter, err := e.ForBinding(binding)
	if err != nil {
		return err
	}
	launcher, ok := adapter.(rt.NativeLauncher)
	if !ok {
		return rt.ErrUnsupported
	}
	finalized, err := e.retireWarmExecution(ctx, binding, launch, launcher, adapter)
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
	_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=? WHERE name=? AND route_json=?
		AND launch_json=? AND claimed_operation=?`, warmSlotRetired, slot.name, slot.routeJSON, slot.launchJSON, warmSlotDraining)
	return err
}

func (e *Engine) retireWarmExecution(ctx context.Context, binding registry.Binding, launch rt.LaunchSubmission,
	launcher rt.NativeLauncher, adapter rt.Adapter) (bool, error) {
	launchProof, err := launcher.QueryOperation(ctx, launch.OperationID)
	empty := launch.Expected
	var live rt.ExecutionRef
	if !launchReceiptMissing(err) {
		if err != nil {
			return false, err
		}
		live, err = warmLaunchExecution(launchProof, binding.RuntimeBundleID, launch)
		if err != nil || launchProof.Phase == "NEW" {
			return false, err
		}
		if live.IncarnationID != "" {
			empty.ExecutionEpoch = live.ExecutionEpoch
		}
	}
	return retireWarmBinding(ctx, binding, launcher, adapter, launch.OperationID, empty, live)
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
	binding.RuntimeInstanceObjectID = empty.InstanceID
	id := original + "-drain-retire"
	expected := workerclient.Execution{InstanceID: empty.InstanceID, Epoch: empty.ExecutionEpoch}
	args := map[string]string{"name": binding.RuntimeName}
	digest, err := workerclient.LifecycleDigest(retireInstanceMethod, id, expected, args)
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
	if receipt.Revision <= 0 || !receiptMatches(receipt, id, "retire_instance", digest, binding.RuntimeBundleID,
		expected.InstanceID, expected.Epoch, nil) || receipt.Execution != nil || receipt.Decision != "NONE" ||
		(receipt.Phase != "NEW" && receipt.Phase != "COMPLETED") {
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
	disposition := "EXITED"
	if inventory.Inventory.SourceDisposition == "STANDBY" {
		// The manual Worker Stop contract requires RUNNING. Only an exact
		// private standby may be woken as part of this drain.
		kind, disposition = rt.Wake, "RUNNING"
	} else if inventory.Inventory.SourceDisposition != "RUNNING" || !inventory.Inventory.StopBarrier {
		return rt.ErrUnsupported
	}
	// Replay the same operation unless the Worker proves the original attempt
	// aborted with the same stable disposition. Keep retry IDs bounded.
	for attempt := 0; attempt < 4; attempt++ {
		id := original + "-drain-" + kind + "-" + strconv.Itoa(attempt)
		in := rt.NativeSubmission{OperationID: id, Kind: kind, Expected: live}
		in.RequestDigest = fmt.Sprintf("sha256:%x", sha256.Sum256(JSON(in)))
		receipt, err := launcher.QueryOperation(ctx, id)
		if launchReceiptMissing(err) {
			receipt, err = launcher.SubmitNative(ctx, in)
		}
		if err != nil {
			return err
		}
		if receipt.Revision <= 0 || !receiptMatches(receipt, id, kind, in.RequestDigest, bundle,
			live.InstanceID, live.ExecutionEpoch, &live.IncarnationID) || receipt.Native == nil ||
			receipt.Native.Mode != "managed" {
			return registry.ErrStaleObservation
		}
		switch receipt.Phase {
		case "NEW":
			if receipt.Decision == "NONE" {
				return nil
			}
		case "COMPLETED":
			if receipt.Decision == "NONE" && receipt.Native.Stage == "complete" && receipt.Native.SourceDisposition == disposition {
				return nil
			}
		case "ABORTED":
			if receipt.Decision == "ABORT" && receipt.Native.Stage == "aborted" &&
				receipt.Native.SourceDisposition == inventory.Inventory.SourceDisposition {
				continue
			}
		}
		return registry.ErrStaleObservation
	}
	return fmt.Errorf("%w: private golden drain %s exhausted its confirmed attempts", rt.ErrUnavailable, kind)
}
