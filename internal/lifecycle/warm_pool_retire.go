package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	rows, err := e.DB.ReadDB().QueryContext(ctx,
		`SELECT name FROM warm_pool_slots WHERE claimed_operation=? AND (name=? OR name GLOB ?)`,
		warmSlotRetired, base, base+"-*")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	retired := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		retired[name] = true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	name := base
	for serial := 1; retired[name]; serial++ {
		name = base + "-" + strconv.Itoa(serial)
	}
	return name, nil
}

// drainWarmPool has no dependency on a public machine, binding, or operation
// row. If any active profile cannot be classified, preserve all private slots.
func (e *Engine) drainWarmPool(ctx context.Context) error {
	ctl, err := e.DB.Control(ctx)
	if err != nil || ctl.Maintenance {
		return err
	}
	active := make(map[string]bool, len(e.Config.WarmPool))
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
	var failures error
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

func validGoldenSlotName(name string) bool {
	const prefix = "dfwarm-"
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	digest, suffix, rotated := strings.Cut(strings.TrimPrefix(name, prefix), "-")
	if len(digest) != 24 || strings.ToLower(digest) != digest {
		return false
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return false
	}
	if rotated {
		n, err := strconv.Atoi(suffix)
		return err == nil && n > 0 && strconv.Itoa(n) == suffix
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
		if !warmDrainReceiptMatches(launchProof, binding.RuntimeBundleID, launch.OperationID, rt.Launch,
			launch.RequestDigest, empty.InstanceID, empty.ExecutionEpoch, nil) {
			return false, registry.ErrStaleObservation
		}
		switch launchProof.Phase {
		case "NEW":
			return false, nil
		case "ABORTED":
			if launchProof.Decision != "ABORT" || launchProof.Execution != nil {
				return false, registry.ErrStaleObservation
			}
		case "COMPLETED":
			if launchProof.Decision != "NONE" || launchProof.Execution == nil || launchProof.Execution.IncarnationID == "" ||
				launchProof.Execution.InstanceID != empty.InstanceID || launchProof.Execution.ExecutionEpoch != empty.ExecutionEpoch+1 {
				return false, registry.ErrStaleObservation
			}
			live = *launchProof.Execution
			empty.ExecutionEpoch = live.ExecutionEpoch
		default:
			return false, registry.ErrStaleObservation
		}
	}
	id := launch.OperationID + "-drain-retire"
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
			return false, drainWarmLive(ctx, launcher, launch, binding.RuntimeBundleID, live)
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
	if !warmDrainReceiptMatches(receipt, binding.RuntimeBundleID, id, "retire_instance", digest,
		expected.InstanceID, expected.Epoch, nil) || receipt.Execution != nil || receipt.Decision != "NONE" ||
		(receipt.Phase != "NEW" && receipt.Phase != "COMPLETED") {
		return false, registry.ErrStaleObservation
	}
	return receipt.Phase == "COMPLETED", nil
}

func drainWarmLive(ctx context.Context, launcher rt.NativeLauncher, launch rt.LaunchSubmission, bundle string, live rt.ExecutionRef) error {
	inventory, err := launcher.NativeInventory(ctx, live)
	if err != nil {
		return err
	}
	if inventory.Execution.ExecutionRef != live || inventory.Execution.Phase != "registered" ||
		inventory.Execution.RouteID != "deep" || inventory.Execution.BundleDigest != bundle ||
		inventory.Execution.LastOperationID != launch.OperationID {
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
		id := launch.OperationID + "-drain-" + kind + "-" + strconv.Itoa(attempt)
		in := rt.NativeSubmission{OperationID: id, Kind: kind, Expected: live}
		in.RequestDigest = fmt.Sprintf("sha256:%x", sha256.Sum256(JSON(in)))
		receipt, err := launcher.QueryOperation(ctx, id)
		if launchReceiptMissing(err) {
			receipt, err = launcher.SubmitNative(ctx, in)
		}
		if err != nil {
			return err
		}
		if !warmDrainReceiptMatches(receipt, bundle, id, kind, in.RequestDigest,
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

func warmDrainReceiptMatches(receipt rt.OperationReceipt, bundle, id, kind, digest, instance string, epoch int64, incarnation *string) bool {
	return receipt.OperationID == id && receipt.Kind == kind && receipt.RequestDigest == digest && receipt.RouteID == "deep" &&
		receipt.BundleDigest == bundle && receipt.InstanceID == instance && receipt.ExpectedExecutionEpoch == epoch && receipt.Revision > 0 &&
		(incarnation == nil && receipt.ExpectedIncarnationID == nil ||
			incarnation != nil && receipt.ExpectedIncarnationID != nil && *receipt.ExpectedIncarnationID == *incarnation)
}
