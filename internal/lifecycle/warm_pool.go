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
	"slices"
	"strings"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/execbridge"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/templates"
)

type warmForkIntent struct {
	Name           string            `json:"golden_name"`
	GoldenIdentity string            `json:"golden_machine_id"`
	Target         rt.LaunchBinding  `json:"target"`
	Fork           rt.ForkSubmission `json:"fork"`
	SourceVolumeID string            `json:"source_volume_id"`
}

var errWarmSlotClaimed = errors.New("warm pool slot is unavailable")
var guestMachineID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type warmReadyProof struct {
	rt.ExecutionRef
	RootVolumeID   string                 `json:"root_volume_id"`
	RootGeneration string                 `json:"root_generation"`
	MemoryBackend  string                 `json:"memory_backend,omitempty"`
	Profile        config.WarmPoolProfile `json:"profile"`
	Image          string                 `json:"image"`
	Installation   string                 `json:"installation"`
}

func warmName(installation string, profile config.WarmPoolProfile, route rt.BundleRoute, image string) string {
	key := JSON(struct {
		Installation, Image string
		Profile             config.WarmPoolProfile
		Route               rt.BundleRoute
	}{installation, image, profile, route})
	digest := sha256.Sum256(append([]byte("keyless-golden-v1\x00"), key...))
	return fmt.Sprintf("dfwarm-%x", digest[:12])
}

func (e *Engine) runWarmPool(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var lastError string
	for {
		err := e.maintainWarmPool(ctx)
		if err == nil {
			lastError = ""
		} else if ctx.Err() == nil && err.Error() != lastError {
			slog.Info("warm pool awaiting reconciliation", "error", err)
			lastError = err.Error()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (e *Engine) warmGolden(ctx context.Context, installation, name string, profile config.WarmPoolProfile, template registry.Template, route rt.BundleRoute) error {
	var launchJSON, routeJSON, ready, claimed, goldenIdentity string
	var stored sql.NullString
	err := e.DB.ReadDB().QueryRowContext(ctx, `SELECT launch_json,route_json,ready_incarnation,claimed_operation,guest_machine_id,ready_proof
		FROM warm_pool_slots WHERE name=?`, name).Scan(&launchJSON, &routeJSON, &ready, &claimed, &goldenIdentity, &stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if claimed != "" || ready != "" && stored.Valid {
		return nil
	}
	slot := warmDrainSlot{name: name, routeJSON: routeJSON, launchJSON: launchJSON}
	if !stored.Valid && (ready != "" || goldenIdentity != "") {
		return e.drainWarmSlot(ctx, slot)
	}
	spec, err := templates.ReadSpec(template)
	if err != nil {
		return err
	}
	if spec.BootMode != rt.BootSystem || !spec.ManagedSSH || spec.DesktopProfile != "" || template.GuestRelease != rt.SystemBootProfile {
		return rt.ErrUnsupported
	}
	b := registry.Binding{RuntimeInstanceID: route.InstanceID, RuntimeBundleID: route.BundleID,
		WorkerID: route.Owner(), LocalInstanceID: route.LocalID()}
	adapter, err := e.ForBinding(b)
	if err != nil {
		return err
	}
	launcher, ok := adapter.(rt.NativeLauncher)
	if !ok {
		return rt.ErrUnsupported
	}
	if launchJSON == "" {
		return e.launchGolden(ctx, profile, template.ImageDigest, spec.RootGenerationID, route, b, launcher, name)
	}
	originalRoute, launch, err := slot.originalLaunch()
	if err != nil || originalRoute != route {
		return registry.ErrStaleObservation
	}
	var prepared warmReadyProof
	if stored.Valid {
		if err := json.Unmarshal([]byte(stored.String), &prepared); err != nil {
			return err
		}
	} else {
		receipt, err := launcher.QueryOperation(ctx, launch.OperationID)
		if launchReceiptMissing(err) {
			receipt, err = launcher.SubmitLaunch(ctx, launch)
		}
		if err != nil {
			return err
		}
		live, err := warmLaunchExecution(receipt, route.BundleID, launch)
		if err != nil || receipt.Phase == "NEW" {
			return err
		}
		if live.IncarnationID == "" {
			return e.drainWarmSlot(ctx, slot)
		}
		prepared.ExecutionRef = live
	}
	ref := prepared.ExecutionRef
	if ref.IncarnationID == "" || ref.InstanceID != launch.Expected.InstanceID || ref.ExecutionEpoch != launch.Expected.ExecutionEpoch+1 {
		return registry.ErrStaleObservation
	}
	b.RuntimeInstanceObjectID, b.IncarnationID, b.ExecutionEpoch = ref.InstanceID, ref.IncarnationID, ref.ExecutionEpoch
	client, ok := PolicyClient(adapter, b)
	if !ok {
		return rt.ErrUnsupported
	}
	if !stored.Valid {
		goldenIdentity, err = prepareGolden(ctx, client, WorkerExecution(b), launch.OperationID)
		if err != nil {
			return err
		}
		if _, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET guest_machine_id=?,ready_proof=? WHERE name=? AND launch_json=? AND claimed_operation=''`,
			goldenIdentity, string(JSON(prepared)), name, launchJSON); err != nil {
			return err
		}
	}
	request := rt.NativeSubmission{OperationID: launch.OperationID + "-standby", Expected: ref,
		Kind: rt.Standby, Parameters: rt.NativeParameters{Mode: "managed"}}
	request.RequestDigest = sha256JSON(request)
	standby, err := launcher.QueryOperation(ctx, request.OperationID)
	if launchReceiptMissing(err) {
		policy := rt.DefaultLifecyclePolicy()
		policy.ReclaimPriority, policy.MinRunning, policy.Wake = 0, 0, rt.WakeConditions{}
		if err := deliverPolicy(ctx, client, launch.OperationID+"-policy", WorkerExecution(b), 0, 1, JSON(policy)); err != nil {
			return err
		}
		standby, err = launcher.SubmitNative(ctx, request)
	}
	if err != nil || standby.Phase == "NEW" {
		return err
	}
	if standby.Phase != "COMPLETED" || !receiptMatches(standby, request.OperationID, request.Kind, request.RequestDigest,
		route.BundleID, ref.InstanceID, ref.ExecutionEpoch, &ref.IncarnationID) {
		return registry.ErrStaleObservation
	}
	inv, err := launcher.NativeInventory(ctx, ref)
	if err != nil {
		return err
	}
	if inv.Execution.ExecutionRef != ref || inv.Inventory.SourceDisposition != "STANDBY" || !inv.ForkEligible(rt.IndependentFork) {
		return registry.ErrStaleObservation
	}
	disks := inv.ForkDisks()
	if len(disks) != 1 || disks[0].ReadOnly || disks[0].Role != "root" {
		return registry.ErrStaleObservation
	}
	prepared.Profile, prepared.Image, prepared.Installation = profile, template.ImageDigest, installation
	prepared.RootVolumeID, prepared.RootGeneration = disks[0].VolumeID, launch.Parameters.Disks[0].GenerationID
	if inv.MemoryFork != nil {
		prepared.MemoryBackend = "auto"
	}
	if _, err := inv.MemoryFork.Select(prepared.MemoryBackend); err != nil {
		return err
	}
	var elapsed int64
	err = e.DB.DB().QueryRowContext(ctx, `UPDATE warm_pool_slots SET ready_incarnation=?,ready_proof=json_set(?, '$.preparation_ms',
		max(0,cast(unixepoch('subsec')*1000 as integer)-preparation_started_ms))
		WHERE name=? AND launch_json=? AND claimed_operation='' RETURNING json_extract(ready_proof,'$.preparation_ms')`,
		ref.IncarnationID, string(JSON(prepared)), name, launchJSON).Scan(&elapsed)
	if err == nil {
		slog.Info("warm pool ready", "slot", name, "preparation_ms", elapsed)
	}
	return err
}

// The stream handshake verifies the Guest capability on this exact execution.
// The command waits once for its current systemd startup transaction.
func prepareGolden(ctx context.Context, client workerclient.LifecycleControl, execution workerclient.Execution, id string) (string, error) {
	socket, err := client.OpenScopedGuest(ctx, execution)
	if err != nil {
		return "", err
	}
	defer socket.Close()
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	session, err := execbridge.StartGuest(ctx, socket, execbridge.New(0, "starting"), rt.ExecSessionRequest{
		ID: strings.TrimPrefix(id, "warm_"), ExecRequest: rt.ExecRequest{Command: []string{"/bin/sh", "-eu", "-c", `
case "$(systemctl is-system-running --wait || :)" in running|degraded) ;; *) exit 1;; esac
for unit in ssh.socket ssh.service sandbox-managed-sshd.service; do
    if systemctl is-active --quiet "$unit"; then systemctl stop "$unit"; fi
done
rm -f -- /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub \
    /etc/ssh/sandbox-managed/host_ed25519_key /run/sandbox-ssh-inetd/host_ed25519_key
# Standard Guest SSH can generate its own keys on a subsequent explicit start.
install -d -m 0755 /etc/systemd/system/ssh.service.d
printf '[Service]\nExecStartPre=\nExecStartPre=/usr/bin/ssh-keygen -A\nExecStartPre=/usr/sbin/sshd -t\n' \
    >/etc/systemd/system/ssh.service.d/20-sandbox-machine-keys.conf
systemctl daemon-reload
if [ -f /var/lib/dbus/machine-id ] && [ ! -L /var/lib/dbus/machine-id ]; then
    ln -sf /etc/machine-id /var/lib/dbus/machine-id
fi
exec /sbin/smolvm-identity-helper --prepare-warm`}, TimeoutSeconds: 80},
	}, func(ctx context.Context) error { return ctx.Err() })
	if err != nil {
		return "", err
	}
	var output strings.Builder
	code, _, err := session.Relay(func(stream string, data []byte, _ *string) error {
		if stream == "stdout" {
			if output.Len()+len(data) > 33 {
				return registry.ErrStaleObservation
			}
			output.Write(data)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	id = strings.TrimSpace(output.String())
	if code == nil || *code != 0 || !guestMachineID.MatchString(id) || id == strings.Repeat("0", 32) {
		return "", registry.ErrStaleObservation
	}
	return id, nil
}

func (e *Engine) launchGolden(ctx context.Context, profile config.WarmPoolProfile, image, root string,
	route rt.BundleRoute, b registry.Binding, launcher rt.NativeLauncher, name string,
) error {
	binding, err := launcher.DiscoverLaunchBinding(ctx, name)
	if err != nil {
		return err
	}
	if binding.IncarnationID != nil {
		return registry.ErrStaleObservation
	}
	if route.Owner() != registry.LocalWorkerID {
		root, err = e.DB.TemplateGeneration(ctx, b, image)
		if err != nil {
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
	_, err = e.DB.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,preparation_started_ms)
		VALUES(?,?,?,cast(unixepoch('subsec')*1000 as integer)) ON CONFLICT(name) DO NOTHING`, name, string(JSON(route)), string(JSON(launch)))
	return err
}

func (j *Job) startWarmCreate(ctx context.Context, request Create, binding rt.LaunchBinding, parameters rt.LaunchParameters) (bool, error) {
	if request.ColdStart || j.Op.Kind != "create" || !request.Start || parameters.Network != nil ||
		parameters.LiveComputeGrowth || len(parameters.Disks) != 1 || j.Intent.BootEnvironment != nil || j.Intent.WarmBypassed {
		return false, nil
	}
	if _, ok := j.Runtime.(rt.NativeForkControl); !ok {
		return false, nil
	}
	route := j.Binding.BundleRoute()
	p := config.WarmPoolProfile{TemplateID: request.TemplateID, RuntimeInstanceID: route.InstanceID,
		CPUCount: parameters.CPUs, MemoryMiB: parameters.MemoryMiB, MemoryForkProfile: parameters.MemoryForkProfile}
	if !slices.Contains(j.Config.WarmPool, p) {
		return false, nil
	}
	var name, ready, goldenIdentity, evidence string
	err := j.DB.ReadDB().QueryRowContext(ctx, `SELECT s.name,s.ready_incarnation,s.guest_machine_id,s.ready_proof
		FROM warm_pool_slots s JOIN templates t ON t.id=? JOIN meta m ON m.id=1
		WHERE s.claimed_operation='' AND s.ready_incarnation<>'' AND s.guest_machine_id<>'' AND s.route_json=?
		AND json_extract(s.ready_proof,'$.profile')=? AND json_extract(s.ready_proof,'$.image')=t.image_digest
		AND json_extract(s.ready_proof,'$.installation')=m.installation_id AND m.maintenance=0
		AND json_extract(s.ready_proof,'$.instance_id')=json_extract(s.launch_json,'$.expected.instance_id')
		AND json_extract(s.ready_proof,'$.execution_epoch')=json_extract(s.launch_json,'$.expected.execution_epoch')+1`,
		p.TemplateID, string(JSON(route)), string(JSON(p))).Scan(&name, &ready, &goldenIdentity, &evidence)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	var prepared warmReadyProof
	if err := json.Unmarshal([]byte(evidence), &prepared); err != nil || prepared.InstanceID == "" || prepared.IncarnationID != ready || prepared.ExecutionEpoch <= 0 || prepared.RootVolumeID == "" {
		return false, registry.ErrStaleObservation
	}
	if prepared.RootGeneration != parameters.Disks[0].GenerationID {
		return false, nil
	}
	fork := rt.ForkSubmission{OperationID: j.Op.ID + "-warm", Kind: rt.IndependentFork, Expected: prepared.ExecutionRef}
	fork.Parameters.Children = []string{j.Binding.RuntimeName}
	fork.Parameters.MemoryForkBackend = prepared.MemoryBackend
	fork.RequestDigest = nativeForkDigest(fork)
	j.Intent.WarmFork = &warmForkIntent{Name: name, GoldenIdentity: goldenIdentity, Target: binding, Fork: fork, SourceVolumeID: prepared.RootVolumeID}
	err = j.StageApply(ctx, "worker_warm_fork", "running", func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=?
				WHERE name=? AND ready_incarnation=? AND guest_machine_id=? AND ready_proof=? AND claimed_operation=''`,
			j.Op.ID, name, ready, goldenIdentity, evidence)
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

func (j *Job) driveWarmCreate(ctx context.Context, launcher rt.NativeLauncher) error {
	intent := j.Intent.WarmFork
	control, forks := j.Runtime.(rt.NativeForkControl)
	fork := intent.Fork
	j.Written = true
	if !forks || fork.RequestDigest != nativeForkDigest(fork) || fork.OperationID != j.Op.ID+"-warm" ||
		len(fork.Parameters.Children) != 1 || fork.Parameters.Children[0] != j.Binding.RuntimeName {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create has no verified Fork intent"})
	}
	receipt, err := control.QueryOperation(ctx, fork.OperationID)
	if launchReceiptMissing(err) {
		if intent.SourceVolumeID == "" {
			return j.failWarmIdentity(ctx)
		}
		if err = j.DB.CheckGuestDispatch(ctx, j.Op.ID); err != nil {
			return j.fail(ctx, err)
		}
		receipt, err = control.SubmitFork(ctx, fork)
		if refusal := nativeRefusal(err); refusal != nil {
			if _, query := control.QueryOperation(ctx, fork.OperationID); launchReceiptMissing(query) {
				var fault *rt.Error
				changed := errors.As(err, &fault) && (fault.NativeCode == "E_STALE_EXECUTION" || fault.NativeCode == "E_NATIVE_UNBOUND" || fault.NativeCode == "E_STATE_CONFLICT" || fault.NativeCode == "E_VOLUME_CONFLICT")
				return j.fallbackWarmCreate(ctx, launcher, changed)
			}
		}
	}
	if err != nil {
		return err
	}
	if !receiptMatches(receipt, fork.OperationID, fork.Kind, fork.RequestDigest, j.Binding.RuntimeBundleID,
		fork.Expected.InstanceID, fork.Expected.ExecutionEpoch, &fork.Expected.IncarnationID) || receipt.Fork == nil {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create Fork receipt differs from its intent"})
	}
	if receipt.Phase == "NEW" {
		return j.awaitNativeRevision(ctx, receipt, nil)
	}
	if !receipt.Fork.SourceReleased || receipt.Fork.OriginalSourceDisposition != "STANDBY" || len(receipt.Fork.Children) != 1 {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create lacks golden source release"})
	}
	child := receipt.Fork.Children[0]
	if child.Name != j.Binding.RuntimeName || child.InstanceID != intent.Target.InstanceID {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create child differs from its allocated Worker slot"})
	}
	if child.Phase == "ABORTED" && child.IncarnationID == nil {
		if intent.SourceVolumeID == "" {
			return j.failWarmIdentity(ctx)
		}
		return j.fallbackWarmCreate(ctx, launcher, false)
	}
	if receipt.Phase != "COMPLETED" || child.Phase != "COMPLETED" || child.IncarnationID == nil ||
		*child.IncarnationID == fork.Expected.IncarnationID || child.ExecutionEpoch != intent.Target.ExecutionEpoch+1 ||
		child.HasProductVolumes {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create lacks an independent completed child"})
	}
	ref := rt.ExecutionRef{InstanceID: child.InstanceID, IncarnationID: *child.IncarnationID, ExecutionEpoch: child.ExecutionEpoch}
	if intent.SourceVolumeID == "" || j.Intent.Stage == "warm_identity_cleanup" {
		return j.discardWarmChild(ctx, launcher, child.OperationID, ref)
	}
	proofs, err := forkWitnesses(ctx, control, receipt, true)
	if err != nil {
		return err
	}
	proof := proofs[0]
	if proof == nil {
		return rt.ErrUnavailable
	}
	inv := proof.VerifiedInventory()
	if !validRunningInventory(inv, ref, j.Binding.RuntimeBundleID) {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create child is not the exact registered execution"})
	}
	disks := inv.ForkDisks()
	identity := proof.GuestIdentity
	if identity == nil || identity.Hostname == "" || !guestMachineID.MatchString(identity.MachineID) || identity.MachineID == intent.GoldenIdentity ||
		intent.GoldenIdentity == "" || len(disks) != 1 || disks[0].Role != "root" || disks[0].ReadOnly ||
		identity.SourceVolumeID != intent.SourceVolumeID || disks[0].VolumeID == identity.SourceVolumeID ||
		identity.SourceHead == "" || identity.NextSourceHead == "" || disks[0].WritableHeadID == identity.SourceHead || disks[0].WritableHeadID == identity.NextSourceHead {
		return j.discardWarmChild(ctx, launcher, child.OperationID, ref)
	}
	observation := runningNativeObservation(j.Binding, ref, inv)
	observation.Native.VerifiedLaunch = true
	observation.Native.StopBarrier = &inv.Inventory.StopBarrier
	return j.Done(ctx, registry.TransitionRequest{Observation: &observation, Effect: registry.EffectApplied, PromoteBinding: true,
		Apply: j.releaseWarmSlot(intent.Name, false), DesiredPower: "running", Result: JSON(map[string]any{"machine_id": j.Op.MachineID,
			"boot_mode": rt.BootSystem, "execution_epoch": ref.ExecutionEpoch, "launch_path": "warm_pool",
			"selected_memory_fork_backend": receipt.Fork.SelectedMemoryForkBackend,
			"guest_machine_id":             identity.MachineID, "hostname": identity.Hostname})})
}

func (j *Job) discardWarmChild(ctx context.Context, launcher rt.NativeLauncher, original string, ref rt.ExecutionRef) error {
	if j.Intent.Stage != "warm_identity_cleanup" {
		if err := j.Stage(ctx, "warm_identity_cleanup", ""); err != nil {
			return err
		}
	}
	empty := rt.LaunchBinding{InstanceID: ref.InstanceID, ExecutionEpoch: ref.ExecutionEpoch}
	done, err := retireWarmBinding(ctx, j.Binding, launcher, j.Runtime, original, empty, ref)
	if err != nil || !done {
		return err
	}
	// The stopped writer and retired instance are both verified by the Worker.
	return j.failWarmIdentity(ctx)
}

func (j *Job) failWarmIdentity(ctx context.Context) error {
	return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone, Apply: j.releaseWarmSlot(j.Intent.WarmFork.Name, true),
		Error: JSON(map[string]string{"code": "WARM_IDENTITY_UNPROVEN", "message": "no child was published with a verified Guest identity", "retry": "after_precondition"})})
}

func (j *Job) releaseWarmSlot(name string, invalidate bool) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation='',ready_proof=CASE WHEN ? THEN NULL ELSE ready_proof END WHERE name=? AND claimed_operation=?`, invalidate, name, j.Op.ID)
		return err
	}
}

func (j *Job) fallbackWarmCreate(ctx context.Context, launcher rt.NativeLauncher, invalidate bool) error {
	stopped, err := launcher.DiscoverLaunchBinding(ctx, j.Binding.RuntimeName)
	if err != nil {
		return err
	}
	if stopped != j.Intent.WarmFork.Target {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "warm Create target is no longer the original empty slot"})
	}
	name := j.Intent.WarmFork.Name
	j.Intent.WarmFork, j.Intent.WarmBypassed, j.Written = nil, true, false
	return j.StageApply(ctx, "warm_fallback", "running", j.releaseWarmSlot(name, invalidate))
}
