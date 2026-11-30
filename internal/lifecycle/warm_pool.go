package lifecycle

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

type warmForkIntent struct {
	Name           string                `json:"golden_name"`
	GoldenIdentity string                `json:"golden_machine_id"`
	Target         rt.LaunchBinding      `json:"target"`
	Fork           rt.ForkSubmission     `json:"fork"`
	Disks          []rt.ForkDiskEvidence `json:"golden_disks"`
}

var errWarmSlotClaimed = errors.New("warm pool slot is unavailable")
var guestMachineID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func verifiedWarmIdentity(result rt.ExecResult) string {
	identity := strings.TrimSpace(string(result.Stdout))
	if result.ExitCode != 0 || !guestMachineID.MatchString(identity) || identity == strings.Repeat("0", 32) {
		return ""
	}
	return identity
}

func warmName(installation string, profile config.WarmPoolProfile, route rt.BundleRoute, image string) string {
	key := JSON(struct {
		Installation, Image string
		Profile             config.WarmPoolProfile
		Route               rt.BundleRoute
	}{installation, image, profile, route})
	digest := sha256.Sum256(key)
	return fmt.Sprintf("dfwarm-%x", digest[:12])
}

func (e *Engine) runWarmPool(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	lastError := make(map[config.WarmPoolProfile]string)
	lastDrainError := ""
	for {
		drain, cancel := context.WithTimeout(ctx, 6*time.Second)
		err := e.drainWarmPool(drain)
		cancel()
		if err == nil {
			lastDrainError = ""
		} else if ctx.Err() == nil && err.Error() != lastDrainError {
			slog.Info("warm pool awaiting retirement", "error", err)
			lastDrainError = err.Error()
		}
		for _, profile := range e.Config.WarmPool {
			probe, cancel := context.WithTimeout(ctx, 12*time.Second)
			err := e.warmGolden(probe, profile)
			cancel()
			if err != nil && ctx.Err() == nil {
				if lastError[profile] != err.Error() {
					slog.Info("warm pool awaiting preparation", "template", profile.TemplateID, "error", err)
					lastError[profile] = err.Error()
				}
			} else {
				delete(lastError, profile)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (e *Engine) warmGolden(ctx context.Context, profile config.WarmPoolProfile) error {
	ctl, err := e.DB.Control(ctx)
	if err != nil || ctl.Maintenance {
		return err
	}
	template, err := e.DB.GetTemplate(ctx, profile.TemplateID)
	if err != nil {
		return err
	}
	spec, err := templates.ReadSpec(template)
	if err != nil {
		return err
	}
	if spec.BootMode != rt.BootSystem || !spec.ManagedSSH || spec.DesktopProfile != "" ||
		template.GuestRelease != rt.SystemBootProfile {
		return rt.ErrUnsupported
	}
	route, err := e.DB.GetRuntimeRoute(ctx, profile.RuntimeInstanceID)
	if err != nil {
		return err
	}
	b := registry.Binding{RuntimeInstanceID: route.InstanceID, RuntimeBundleID: route.BundleID,
		WorkerID: route.Owner(), LocalInstanceID: route.LocalID()}
	adapter, err := e.ForBinding(b)
	if err != nil {
		return err
	}
	launcher, launches := adapter.(rt.NativeLauncher)
	guest, manages := adapter.(rt.NativeGuestControl)
	if !launches || !manages {
		return rt.ErrUnsupported
	}
	if _, forks := adapter.(rt.NativeForkControl); !forks {
		return rt.ErrUnsupported
	}
	name, err := e.warmGoldenSlotName(ctx, warmName(ctl.InstallationID, profile, route, template.ImageDigest))
	if err != nil {
		return err
	}
	if _, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=''
		WHERE name=? AND claimed_operation IN (SELECT id FROM operations
			WHERE kind='create' AND state IN ('succeeded','failed','cancelled') AND effect IN ('none','applied'))`, name); err != nil {
		return err
	}
	binding, err := launcher.DiscoverLaunchBinding(ctx, name)
	if err != nil {
		return err
	}
	var launchJSON, routeJSON, ready, claimed, goldenIdentity string
	err = e.DB.ReadDB().QueryRowContext(ctx, `SELECT launch_json,route_json,ready_incarnation,claimed_operation,guest_machine_id
		FROM warm_pool_slots WHERE name=?`, name).Scan(&launchJSON, &routeJSON, &ready, &claimed, &goldenIdentity)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if claimed != "" {
		return nil
	}
	var launch rt.LaunchSubmission
	if launchJSON != "" {
		if err := json.Unmarshal([]byte(launchJSON), &launch); err != nil {
			return err
		}
	}
	if binding.IncarnationID == nil {
		if launch.OperationID != "" && launch.Expected != binding {
			return e.drainWarmSlot(ctx, warmDrainSlot{name: name, routeJSON: routeJSON, launchJSON: launchJSON})
		}
		return e.launchGolden(ctx, profile, template.ImageDigest, spec.RootGenerationID, route, b, launcher, name, binding, launch)
	}
	ref := rt.ExecutionRef{InstanceID: binding.InstanceID, IncarnationID: *binding.IncarnationID, ExecutionEpoch: binding.ExecutionEpoch}
	if launch.OperationID == "" {
		return registry.ErrStaleObservation
	}
	proof, err := launcher.QueryOperation(ctx, launch.OperationID)
	if err != nil {
		return err
	}
	if proof.Phase != "COMPLETED" || proof.Kind != rt.Launch || proof.RequestDigest != launch.RequestDigest ||
		proof.Execution == nil || *proof.Execution != ref || proof.RouteID != "deep" || proof.BundleDigest != route.BundleID {
		return registry.ErrStaleObservation
	}
	// The golden has an empty authorized_keys file. Its private listener
	// identity exists only to initialize the service before captures.
	if ready != ref.IncarnationID {
		inv, err := launcher.NativeInventory(ctx, ref)
		if err != nil {
			return err
		}
		if inv.Inventory.SourceDisposition == "RUNNING" {
			if err := guest.GuestPing(ctx, ref); err != nil {
				return err
			}
			private, public, err := e.SSHHostKey(name)
			if err != nil {
				return err
			}
			defer clear(private)
			if _, err := installSystemSSH(ctx, ref, guest, private, public, nil); err != nil {
				return err
			}
			id, err := guest.GuestExec(ctx, ref, rt.ExecRequest{Command: []string{"/bin/cat", "/etc/machine-id"}, TimeoutSeconds: 5})
			if err != nil {
				return err
			}
			goldenIdentity = verifiedWarmIdentity(id)
			if goldenIdentity == "" {
				return registry.ErrStaleObservation
			}
			if _, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET guest_machine_id=? WHERE name=? AND launch_json=?`,
				goldenIdentity, name, launchJSON); err != nil {
				return err
			}
			b.RuntimeInstanceObjectID, b.IncarnationID, b.ExecutionEpoch = ref.InstanceID, ref.IncarnationID, ref.ExecutionEpoch
			client, ok := PolicyClient(adapter, b)
			if !ok {
				return rt.ErrUnsupported
			}
			policy := rt.DefaultLifecyclePolicy()
			policy.ReclaimPriority, policy.MinRunning = 0, 0
			policy.Wake = rt.WakeConditions{}
			if err := deliverPolicy(ctx, client, launch.OperationID+"-policy", WorkerExecution(b), 0, 1, JSON(policy)); err != nil {
				return err
			}
			request := rt.NativeSubmission{OperationID: launch.OperationID + "-standby", Expected: ref,
				Kind: rt.Standby, Parameters: rt.NativeParameters{Mode: "managed"}}
			request.RequestDigest = fmt.Sprintf("sha256:%x", sha256.Sum256(JSON(request)))
			_, err = launcher.SubmitNative(ctx, request)
			return err
		}
		if goldenIdentity == "" || inv.Inventory.SourceDisposition != "STANDBY" || !inv.ForkEligible(rt.IndependentFork) {
			return nil
		}
		standby, err := launcher.QueryOperation(ctx, launch.OperationID+"-standby")
		if err != nil {
			return err
		}
		if standby.Phase != "COMPLETED" || standby.ExpectedIncarnationID == nil ||
			*standby.ExpectedIncarnationID != ref.IncarnationID || standby.ExpectedExecutionEpoch != ref.ExecutionEpoch {
			return registry.ErrStaleObservation
		}
		_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET ready_incarnation=? WHERE name=? AND launch_json=?`,
			ref.IncarnationID, name, launchJSON)
		return err
	}
	return nil
}

func (e *Engine) launchGolden(ctx context.Context, profile config.WarmPoolProfile, image, root string,
	route rt.BundleRoute, b registry.Binding, launcher rt.NativeLauncher, name string,
	binding rt.LaunchBinding, prior rt.LaunchSubmission,
) error {
	if route.Owner() != registry.LocalWorkerID {
		var err error
		root, err = e.DB.TemplateGeneration(ctx, b, image)
		if err != nil {
			return err
		}
	}
	if prior.OperationID != "" && prior.Expected == binding {
		receipt, err := launcher.QueryOperation(ctx, prior.OperationID)
		if launchReceiptMissing(err) {
			_, err = launcher.SubmitLaunch(ctx, prior)
			return err
		}
		if err != nil || receipt.Phase != "ABORTED" {
			return err
		}
	}
	id, err := registry.NewID("warm_")
	if err != nil {
		return err
	}
	launch := rt.LaunchSubmission{
		OperationID: id, Expected: binding, Kind: rt.Launch,
		Parameters: rt.LaunchParameters{Name: name, BootProfile: rt.SystemBootProfile, Init: "/sbin/init",
			CPUs: profile.CPUCount, MemoryMiB: profile.MemoryMiB, MemoryForkProfile: profile.MemoryForkProfile, Args: []string{},
			Disks: []rt.LaunchDisk{{AttachmentID: name + "-root", DeviceID: "root", Role: "root", GenerationID: root}}},
	}
	launch.RequestDigest = launchDigest(launch)
	write, err := e.DB.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json) VALUES(?,?,?)
		ON CONFLICT(name) DO UPDATE SET launch_json=excluded.launch_json,ready_incarnation='',guest_machine_id=''
		WHERE warm_pool_slots.claimed_operation='' AND warm_pool_slots.launch_json=?`,
		name, string(JSON(route)), string(JSON(launch)), string(JSON(prior)))
	if err != nil {
		return err
	}
	changed, err := write.RowsAffected()
	if err != nil || changed != 1 {
		return err
	}
	_, err = launcher.SubmitLaunch(ctx, launch)
	return err
}

func (j *Job) startWarmCreate(ctx context.Context, request Create, binding rt.LaunchBinding, parameters rt.LaunchParameters) (bool, error) {
	if request.ColdStart || j.Op.Kind != "create" || !request.Start || parameters.Network != nil ||
		parameters.LiveComputeGrowth || len(parameters.Disks) != 1 || j.Intent.BootEnvironment != nil || j.Intent.WarmBypassed {
		return false, nil
	}
	control, ok := j.Runtime.(rt.NativeForkControl)
	if !ok {
		return false, nil
	}
	template, err := j.DB.GetTemplate(ctx, request.TemplateID)
	if err != nil {
		return true, err
	}
	ctl, err := j.DB.Control(ctx)
	if err != nil {
		return true, err
	}
	route := j.Binding.BundleRoute()
	for _, p := range j.Config.WarmPool {
		if p.TemplateID != request.TemplateID || p.RuntimeInstanceID != route.InstanceID || p.CPUCount != parameters.CPUs ||
			p.MemoryMiB != parameters.MemoryMiB || p.MemoryForkProfile != parameters.MemoryForkProfile {
			continue
		}
		name, err := j.warmGoldenSlotName(ctx, warmName(ctl.InstallationID, p, route, template.ImageDigest))
		if err != nil {
			return true, err
		}
		slot := warmDrainSlot{name: name}
		var ready, goldenIdentity string
		err = j.DB.ReadDB().QueryRowContext(ctx, `SELECT ready_incarnation,guest_machine_id,route_json,launch_json FROM warm_pool_slots
			WHERE name=? AND ready_incarnation<>'' AND guest_machine_id<>'' AND claimed_operation=''`, name).
			Scan(&ready, &goldenIdentity, &slot.routeJSON, &slot.launchJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return true, err
		}
		goldenRoute, goldenLaunch, err := slot.originalLaunch()
		if err != nil || goldenRoute != route || goldenLaunch.Parameters.Disks[0].GenerationID != parameters.Disks[0].GenerationID {
			return false, nil
		}
		ref, err := control.DiscoverExecution(ctx, name)
		if err != nil || ref.IncarnationID != ready || ref.InstanceID != goldenLaunch.Expected.InstanceID ||
			ref.ExecutionEpoch != goldenLaunch.Expected.ExecutionEpoch+1 {
			return false, nil
		}
		inv, err := control.NativeInventory(ctx, ref)
		if err != nil || inv.Execution.ExecutionRef != ref || inv.Execution.BundleDigest != route.BundleID ||
			inv.Execution.LastOperationID != goldenLaunch.OperationID ||
			inv.Inventory.SourceDisposition != "STANDBY" || !inv.ForkEligible(rt.IndependentFork) {
			return false, nil
		}
		disks := inv.ForkDisks()
		if len(disks) != 1 || disks[0].Role != "root" || disks[0].ReadOnly {
			return false, nil
		}
		fork := rt.ForkSubmission{OperationID: j.Op.ID + "-warm", Kind: rt.IndependentFork, Expected: ref}
		fork.Parameters.Children = []string{j.Binding.RuntimeName}
		if inv.MemoryFork != nil {
			fork.Parameters.MemoryForkBackend = "auto"
		}
		if _, err := inv.MemoryFork.Select(fork.Parameters.MemoryForkBackend); err != nil {
			return false, nil
		}
		fork.RequestDigest = nativeForkDigest(fork)
		j.Intent.WarmFork = &warmForkIntent{Name: name, GoldenIdentity: goldenIdentity, Target: binding, Fork: fork, Disks: disks}
		err = j.StageApply(ctx, "worker_warm_fork", "running", func(ctx context.Context, tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=?
				WHERE name=? AND ready_incarnation=? AND guest_machine_id=? AND launch_json=? AND claimed_operation=''`,
				j.Op.ID, name, ready, goldenIdentity, slot.launchJSON)
			if err != nil {
				return err
			}
			rows, err := res.RowsAffected()
			if err == nil && rows != 1 {
				return errWarmSlotClaimed
			}
			return err
		})
		if errors.Is(err, errWarmSlotClaimed) {
			j.Intent.WarmFork = nil
			return false, nil
		}
		return true, err
	}
	return false, nil
}

func (j *Job) driveWarmCreate(ctx context.Context, launcher rt.NativeLauncher) error {
	intent := j.Intent.WarmFork
	control, forks := j.Runtime.(rt.NativeForkControl)
	guest, manages := j.Runtime.(rt.NativeGuestControl)
	fork := intent.Fork
	j.Written = true
	if !forks || !manages || fork.RequestDigest != nativeForkDigest(fork) || fork.OperationID != j.Op.ID+"-warm" ||
		len(fork.Parameters.Children) != 1 || fork.Parameters.Children[0] != j.Binding.RuntimeName {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create has no verified Fork intent"})
	}
	receipt, err := control.QueryOperation(ctx, fork.OperationID)
	if launchReceiptMissing(err) {
		if err = j.DB.CheckGuestDispatch(ctx, j.Op.ID); err != nil {
			return j.fail(ctx, err)
		}
		receipt, err = control.SubmitFork(ctx, fork)
		if refusal := nativeRefusal(err); refusal != nil {
			if _, query := control.QueryOperation(ctx, fork.OperationID); launchReceiptMissing(query) {
				return j.fallbackWarmCreate(ctx, launcher)
			}
		}
	}
	if err != nil {
		return err
	}
	if receipt.OperationID != fork.OperationID || receipt.Kind != fork.Kind || receipt.RequestDigest != fork.RequestDigest ||
		receipt.RouteID != "deep" || receipt.BundleDigest != j.Binding.RuntimeBundleID || receipt.InstanceID != fork.Expected.InstanceID ||
		receipt.ExpectedExecutionEpoch != fork.Expected.ExecutionEpoch || receipt.ExpectedIncarnationID == nil ||
		*receipt.ExpectedIncarnationID != fork.Expected.IncarnationID || receipt.Fork == nil {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create Fork receipt differs from its intent"})
	}
	if receipt.Phase == "NEW" {
		return j.awaitNativeRevision(ctx, receipt, nil)
	}
	if !receipt.Fork.SourceReleased || len(receipt.Fork.Children) != 1 {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create lacks golden source release"})
	}
	child := receipt.Fork.Children[0]
	if child.Name != j.Binding.RuntimeName || child.InstanceID != intent.Target.InstanceID {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create child differs from its allocated Worker slot"})
	}
	if child.Phase == "ABORTED" && child.IncarnationID == nil {
		return j.fallbackWarmCreate(ctx, launcher)
	}
	if receipt.Phase != "COMPLETED" || child.Phase != "COMPLETED" || child.IncarnationID == nil ||
		*child.IncarnationID == fork.Expected.IncarnationID || child.ExecutionEpoch != intent.Target.ExecutionEpoch+1 ||
		child.HasProductVolumes {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create lacks an independent completed child"})
	}
	ref, err := control.DiscoverExecution(ctx, child.Name)
	if err != nil {
		return err
	}
	inv, err := control.NativeInventory(ctx, ref)
	if err != nil {
		return err
	}
	if ref != (rt.ExecutionRef{InstanceID: child.InstanceID, IncarnationID: *child.IncarnationID, ExecutionEpoch: child.ExecutionEpoch}) ||
		inv.Execution.ExecutionRef != ref || inv.Execution.BundleDigest != j.Binding.RuntimeBundleID ||
		inv.Execution.Phase != "registered" || inv.Inventory.SourceDisposition != "RUNNING" {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create child is not the exact registered execution"})
	}
	disks := inv.ForkDisks()
	if len(intent.Disks) != 1 || len(disks) != 1 || disks[0].Role != "root" || disks[0].ReadOnly ||
		disks[0].VolumeID == intent.Disks[0].VolumeID || disks[0].WritableHeadID == intent.Disks[0].WritableHeadID {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create child lacks an independent root writer"})
	}
	// The Worker has already installed the fresh ID, hostname and entropy
	// under the native activation gate. Reuse that identity across retries.
	identityStarted := time.Now()
	identity, err := guest.GuestExec(ctx, ref, rt.ExecRequest{Command: []string{"/bin/sh", "-eu", "-c",
		`id=$(cat /etc/machine-id)
test -n "$id"
test "$id" != "$1"
umask 077
state=/run/sandbox-warm-identity
exec 9>"$state.lock"
flock -x 9
if [ "$(cat "$state" 2>/dev/null || true)" != "$id" ]; then
    if [ -f /var/lib/dbus/machine-id ] && [ ! -L /var/lib/dbus/machine-id ]; then
        printf '%s\n' "$id" >/var/lib/dbus/machine-id
    fi
    cat /proc/sys/kernel/hostname >/etc/hostname
    pids=
    for key in /etc/ssh/ssh_host_*_key; do
        [ -f "$key" ] || continue
        (
            type=${key##*/ssh_host_}
            type=${type%_key}
            rm -f "$key.sandbox-new" "$key.sandbox-new.pub"
            ssh-keygen -q -t "$type" -N '' -f "$key.sandbox-new"
            mv -f "$key.sandbox-new" "$key"
            mv -f "$key.sandbox-new.pub" "$key.pub"
        ) &
        pids="$pids $!"
    done
    status=0
    for pid in $pids; do
        wait "$pid" || status=1
    done
    test "$status" = 0
    if systemctl is-active --quiet ssh.service; then
        systemctl reload-or-restart ssh.service
    fi
    printf '%s\n' "$id" >"$state"
fi
printf '%s\n' "$id"`, "sandbox-warm-identity", intent.GoldenIdentity}, TimeoutSeconds: 10})
	if err != nil {
		return err
	}
	if guestID := verifiedWarmIdentity(identity); guestID == "" || guestID == intent.GoldenIdentity || intent.GoldenIdentity == "" {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create could not verify fresh Guest identity"})
	}
	identityElapsed := time.Since(identityStarted)
	sshStarted := time.Now()
	keys, err := j.authorizedSSHKeys(ctx)
	if err != nil {
		return err
	}
	private, public, err := j.SSHHostKey(j.Op.MachineID)
	if err != nil {
		return err
	}
	defer clear(private)
	key, err := installSystemSSH(ctx, ref, guest, private, public, keys)
	if err != nil {
		return err
	}
	observation := nativeObservation(j.Binding, ref, registry.PowerRunning, j.Binding.RuntimeBundleID+"/"+inv.Inventory.Protocol)
	observation.Native.VerifiedLaunch = true
	observation.Native.StopBarrier = &inv.Inventory.StopBarrier
	observation.Native.ForkCapabilities = observedForkCapabilities(inv)
	observation.Native.ForkStorage = inv.ForkStorage()
	observation.RuntimeIdentity = JSON(rt.Identity{BootID: JSON(inv.Execution.HostBootID), PID: JSON(inv.Execution.PID), StartTime: JSON(inv.Execution.PIDStartTime)})
	observation.GuestManagementStatus = "ready"
	observation.GuestManagementEvidence = JSON(nativeSSHEvidence{Ready: true, Key: key, KeysetDigest: keysetDigest(keys), Execution: ref})
	return j.Done(ctx, registry.TransitionRequest{Observation: &observation, Effect: registry.EffectApplied, PromoteBinding: true,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation='' WHERE name=? AND claimed_operation=?`, intent.Name, j.Op.ID)
			return err
		},
		DesiredPower: "running", Result: JSON(map[string]any{"machine_id": j.Op.MachineID, "boot_mode": rt.BootSystem,
			"execution_epoch": ref.ExecutionEpoch, "launch_path": "warm_pool",
			"selected_memory_fork_backend": receipt.Fork.SelectedMemoryForkBackend,
			"warm_guest_identity_ms":       float64(identityElapsed.Microseconds()) / 1000,
			"warm_ssh_sync_ms":             float64(time.Since(sshStarted).Microseconds()) / 1000})})
}

func (j *Job) fallbackWarmCreate(ctx context.Context, launcher rt.NativeLauncher) error {
	stopped, err := launcher.DiscoverLaunchBinding(ctx, j.Binding.RuntimeName)
	if err != nil {
		return err
	}
	if stopped != j.Intent.WarmFork.Target {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create target is no longer the original empty slot"})
	}
	name := j.Intent.WarmFork.Name
	j.Intent.WarmFork = nil
	j.Intent.WarmBypassed = true
	j.Written = false
	return j.StageApply(ctx, "warm_fallback", "running", func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation='' WHERE name=? AND claimed_operation=?`, name, j.Op.ID)
		return err
	})
}
