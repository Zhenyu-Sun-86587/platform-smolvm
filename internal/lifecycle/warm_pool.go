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

type warmChild struct {
	Target  rt.LaunchBinding  `json:"target"`
	Fork    rt.ForkSubmission `json:"fork"`
	Ready   *warmChildProof   `json:"ready,omitempty"`
	Discard bool              `json:"discard,omitempty"`
}

type warmChildProof struct {
	OperationID string                     `json:"operation_id"`
	Observation registry.Observation       `json:"observation"`
	Native      registry.NativeObservation `json:"native"`
	Identity    rt.GuestIdentity           `json:"identity"`
	Root        rt.ForkDiskEvidence        `json:"root"`
	Backend     string                     `json:"backend"`
}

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
	var stored, child sql.NullString
	err := e.DB.ReadDB().QueryRowContext(ctx, `SELECT launch_json,route_json,ready_incarnation,claimed_operation,guest_machine_id,ready_proof,child_fork
		FROM warm_pool_slots WHERE name=?`, name).Scan(&launchJSON, &routeJSON, &ready, &claimed, &goldenIdentity, &stored, &child)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if claimed != "" || ready != "" {
		return nil
	}
	slot := warmDrainSlot{name: name, routeJSON: routeJSON, launchJSON: launchJSON}
	if !stored.Valid && goldenIdentity != "" {
		return e.drainWarmSlot(ctx, slot)
	}
	b := warmBinding(route, name)
	adapter, err := e.ForBinding(b)
	if err != nil {
		return err
	}
	launcher, ok := adapter.(rt.NativeLauncher)
	if !ok {
		return rt.ErrUnsupported
	}
	if launchJSON == "" {
		spec, err := templates.ReadSpec(template)
		if err != nil {
			return err
		}
		if spec.BootMode != rt.BootSystem || !spec.ManagedSSH || spec.DesktopProfile != "" || template.GuestRelease != rt.SystemBootProfile {
			return rt.ErrUnsupported
		}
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
	if prepared.RootVolumeID != "" {
		return e.prepareWarmChild(ctx, slot, b, launcher, adapter, child, prepared, goldenIdentity)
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
	if standby.Phase != "COMPLETED" || checkedPowerReceipt(standby, request, route.BundleID) != nil {
		return registry.ErrStaleObservation
	}
	inv, err := launcher.NativeInventory(ctx, ref)
	if err != nil {
		return err
	}
	evidence := inv.ForkEvidence()
	if inv.Execution.ExecutionRef != ref || inv.Inventory.SourceDisposition != "STANDBY" || !evidence.Capabilities[rt.FullStateOperationCapability(rt.IndependentFork)].Supported {
		return registry.ErrStaleObservation
	}
	disks := evidence.Disks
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
	if _, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET ready_proof=? WHERE name=? AND claimed_operation=''`,
		string(JSON(prepared)), name); err != nil {
		return err
	}
	return e.prepareWarmChild(ctx, slot, b, launcher, adapter, child, prepared, goldenIdentity)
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
		ID: strings.TrimPrefix(id, "warm_"), ExecRequest: rt.ExecRequest{Cwd: "/", Command: []string{"/bin/sh", "-eu", "-c", `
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
exec /usr/sbin/smolvm-identity-helper --prepare-warm`}, TimeoutSeconds: 80},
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

func warmBinding(route rt.BundleRoute, name string) registry.Binding {
	return registry.Binding{WorkerID: route.Owner(), RuntimeInstanceID: route.InstanceID, LocalInstanceID: route.LocalID(),
		RuntimeBundleID: route.BundleID, RuntimeName: name}
}

func (e *Engine) prepareWarmChild(ctx context.Context, slot warmDrainSlot, b registry.Binding, launcher rt.NativeLauncher,
	adapter rt.Adapter, stored sql.NullString, golden warmReadyProof, goldenIdentity string,
) error {
	control, ok := adapter.(rt.NativeForkControl)
	if !ok {
		return rt.ErrUnsupported
	}
	var child warmChild
	if !stored.Valid {
		id, err := registry.NewID("warm_")
		if err != nil {
			return err
		}
		name := "dfwchild-" + strings.TrimPrefix(id, "warm_")
		child.Target, err = launcher.DiscoverLaunchBinding(ctx, name)
		if err != nil {
			return err
		}
		child.Fork = rt.ForkSubmission{OperationID: id, Kind: rt.IndependentFork, Expected: golden.ExecutionRef}
		child.Fork.Parameters.Children = []string{name}
		child.Fork.Parameters.MemoryForkBackend = golden.MemoryBackend
		child.Fork.RequestDigest = nativeForkDigest(child.Fork)
		_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=?,preparation_started_ms=unixepoch('subsec')*1000
			WHERE name=? AND claimed_operation='' AND child_fork IS NULL`, string(JSON(child)), slot.name)
		return err
	}
	if err := json.Unmarshal([]byte(stored.String), &child); err != nil || child.Fork.Expected != golden.ExecutionRef {
		return registry.ErrStaleObservation
	}
	receipt, target, ref, err := warmChildExecution(ctx, control, b.RuntimeBundleID, child, !child.Discard)
	if err != nil || receipt.Phase == "NEW" {
		return err
	}
	b.RuntimeName = child.Fork.Parameters.Children[0]
	if child.Discard || ref.IncarnationID == "" {
		finalized, err := retireWarmBinding(ctx, b, launcher, adapter, target.OperationID, child.Target, ref)
		if err != nil || !finalized {
			return err
		}
		_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=NULL WHERE name=? AND child_fork=?`, slot.name, stored.String)
		return err
	}
	proofs, err := forkWitnesses(ctx, control, receipt, true)
	var fault *workerclient.Fault
	if err != nil && (!errors.As(err, &fault) || fault.Code != "E_FENCE_UNPROVEN") {
		return err
	}
	proof := proofs[0]
	observation, disks, proofErr := forkChildObservation(b, child.Fork.Expected, target, proof)
	if proofErr == nil && validWarmIdentity(proof.GuestIdentity, goldenIdentity, golden.RootVolumeID, disks) {
		observation.Native.VerifiedLaunch, observation.Native.StopBarrier = true, &proof.Inventory.StopBarrier
		child.Ready = &warmChildProof{target.OperationID, observation, *observation.Native, *proof.GuestIdentity, disks[0], receipt.Fork.SelectedMemoryForkBackend}
	} else {
		child.Discard = true
	}
	var ready string
	if child.Ready != nil {
		ready = ref.IncarnationID
	}
	var elapsed int64
	err = e.DB.DB().QueryRowContext(ctx, `UPDATE warm_pool_slots SET ready_incarnation=?,child_fork=?,
		ready_proof=json_set(ready_proof,'$.preparation_ms',max(0,cast(unixepoch('subsec')*1000-preparation_started_ms as integer)))
		WHERE name=? AND child_fork=? AND claimed_operation='' RETURNING json_extract(ready_proof,'$.preparation_ms')`,
		ready, string(JSON(child)), slot.name, stored.String).Scan(&elapsed)
	if err == nil && ready != "" {
		slog.Info("warm pool ready", "slot", slot.name, "preparation_ms", elapsed)
	}
	return err
}

func validWarmIdentity(identity *rt.GuestIdentity, goldenIdentity, sourceVolume string, disks []rt.ForkDiskEvidence) bool {
	return identity != nil && identity.Hostname != "" && guestMachineID.MatchString(identity.MachineID) &&
		identity.MachineID != goldenIdentity && identity.MachineID != strings.Repeat("0", 32) && goldenIdentity != "" &&
		len(disks) == 1 && disks[0].Role == "root" && !disks[0].ReadOnly && identity.SourceVolumeID == sourceVolume &&
		disks[0].VolumeID != sourceVolume && identity.SourceHead != "" && identity.NextSourceHead != "" &&
		disks[0].WritableHeadID != identity.SourceHead && disks[0].WritableHeadID != identity.NextSourceHead
}

func warmChildExecution(ctx context.Context, control rt.NativeForkControl, bundle string, child warmChild, submit bool) (
	rt.OperationReceipt, rt.ForkChildReceipt, rt.ExecutionRef, error,
) {
	fork := child.Fork
	var target rt.ForkChildReceipt
	var ref rt.ExecutionRef
	if len(fork.Parameters.Children) != 1 || fork.Kind != rt.IndependentFork || fork.RequestDigest != nativeForkDigest(fork) ||
		child.Target.InstanceID == "" || child.Target.IncarnationID != nil || child.Target.ExecutionEpoch != 0 {
		return rt.OperationReceipt{}, target, ref, registry.ErrStaleObservation
	}
	receipt, err := control.QueryOperation(ctx, fork.OperationID)
	if launchReceiptMissing(err) {
		if !submit {
			return receipt, target, ref, nil
		}
		receipt, err = control.SubmitFork(ctx, fork)
	}
	if err != nil {
		return receipt, target, ref, err
	}
	if !receiptMatches(receipt, fork.OperationID, fork.Kind, fork.RequestDigest, bundle, fork.Expected.InstanceID,
		fork.Expected.ExecutionEpoch, &fork.Expected.IncarnationID) || receipt.Fork == nil || len(receipt.Fork.Children) != 1 ||
		receipt.Fork.OriginalSourceDisposition != "STANDBY" {
		return receipt, target, ref, registry.ErrStaleObservation
	}
	target = receipt.Fork.Children[0]
	if target.Name != fork.Parameters.Children[0] || target.InstanceID != child.Target.InstanceID || target.OperationID == "" {
		return receipt, target, ref, registry.ErrStaleObservation
	}
	if receipt.Phase == "NEW" || target.Phase == "ABORTED" && target.IncarnationID == nil {
		return receipt, target, ref, nil
	}
	if receipt.Phase != "COMPLETED" || !receipt.Fork.SourceReleased || target.Phase != "COMPLETED" ||
		target.IncarnationID == nil || *target.IncarnationID == "" || *target.IncarnationID == fork.Expected.IncarnationID ||
		target.ExecutionEpoch != child.Target.ExecutionEpoch+1 || target.HasProductVolumes {
		return receipt, target, ref, registry.ErrStaleObservation
	}
	ref = rt.ExecutionRef{InstanceID: target.InstanceID, IncarnationID: *target.IncarnationID, ExecutionEpoch: target.ExecutionEpoch}
	return receipt, target, ref, nil
}

func (j *Job) claimWarmChild(ctx context.Context, request Create, root string) (bool, error) {
	route := j.Binding.BundleRoute()
	profile := config.WarmPoolProfile{TemplateID: request.TemplateID, RuntimeInstanceID: route.InstanceID,
		CPUCount: request.Resources.CPUs, MemoryMiB: request.Resources.Memory, MemoryForkProfile: request.MemoryForkProfile}
	if j.Op.Kind != "create" || j.Op.State != registry.Queued || request.ColdStart || !request.Start ||
		request.Network != nil || request.LiveComputeGrowth || !slices.Contains(j.Config.WarmPool, profile) {
		return false, nil
	}
	var child warmChild
	var op registry.Operation
	err := j.DB.Write(ctx, func(tx *sql.Tx) error {
		var name, raw string
		err := tx.QueryRowContext(ctx, `SELECT s.name,s.child_fork
			FROM warm_pool_slots s JOIN templates t ON t.id=? JOIN meta m ON m.id=1
			LEFT JOIN artifact_placements a ON a.runtime_instance_id=? AND a.content_digest=t.image_digest
			WHERE s.claimed_operation='' AND s.ready_incarnation<>'' AND s.child_fork IS NOT NULL
			AND s.route_json=? AND json_extract(s.ready_proof,'$.profile')=?
			AND json_extract(s.ready_proof,'$.image')=t.image_digest AND json_extract(s.ready_proof,'$.installation')=m.installation_id
			AND json_extract(s.ready_proof,'$.root_generation')=CASE WHEN ? THEN ? ELSE a.local_generation_id END
			AND m.maintenance=0 AND m.control_epoch=? AND NOT EXISTS (SELECT 1 FROM volume_attachments
				WHERE machine_id=? AND state='reserved')`, profile.TemplateID, route.InstanceID, string(JSON(route)), string(JSON(profile)),
			route.Owner() == registry.LocalWorkerID, root, j.Op.ControlEpoch, j.Op.MachineID).Scan(&name, &raw)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=NULL,ready_incarnation='' WHERE name=?`, name); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &child); err != nil {
			return err
		}
		if err := registry.CheckGuestDispatch(ctx, tx, j.Op.ID); err != nil {
			return err
		}
		if child.Ready == nil || child.Ready.Native.Execution.IncarnationID == "" || len(child.Fork.Parameters.Children) != 1 {
			return registry.ErrStaleObservation
		}
		name = child.Fork.Parameters.Children[0]
		proof := child.Ready
		proof.Observation.Native, proof.Observation.ExpectedExecutionEpoch = &proof.Native, &j.Binding.ExecutionEpoch
		if _, err := tx.ExecContext(ctx, `UPDATE runtime_bindings SET runtime_name=? WHERE id=? AND status='candidate'`, name, j.Binding.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE operations SET runtime_name=? WHERE id=?`, name, j.Op.ID); err != nil {
			return err
		}
		// The Worker already charged this execution to its real budget.
		if _, err := tx.ExecContext(ctx, `UPDATE placement_reservations SET phase='released',updated_at=unixepoch('subsec')*1000
			WHERE operation_id=? AND phase='reserved'`, j.Op.ID); err != nil {
			return err
		}
		op, err = j.DB.TransitionTx(ctx, tx, j.Op.ID, registry.TransitionRequest{State: registry.Dispatching, Stage: "warm_claim",
			ExpectedVersion: j.Op.Version, Dispatch: JSON(j.Intent), MaxHeavy: j.Config.Lifecycle.Heavy})
		if err != nil {
			return err
		}
		op, err = j.DB.TransitionTx(ctx, tx, j.Op.ID, registry.TransitionRequest{State: registry.Observing, Stage: "warm_claim", ExpectedVersion: op.Version})
		if err != nil {
			return err
		}
		op, err = j.DB.TransitionTx(ctx, tx, j.Op.ID, registry.TransitionRequest{State: registry.Succeeded, Stage: "completed",
			ExpectedVersion: op.Version, Observation: &proof.Observation, Effect: registry.EffectApplied, PromoteBinding: true,
			DesiredPower: "running", Result: JSON(map[string]any{
				"machine_id": j.Op.MachineID, "boot_mode": rt.BootSystem, "execution_epoch": proof.Observation.Native.Execution.ExecutionEpoch,
				"launch_path": "warm_pool", "selected_memory_fork_backend": proof.Backend,
				"guest_machine_id": proof.Identity.MachineID, "hostname": proof.Identity.Hostname,
				"warm_fork_operation_id": child.Fork.OperationID, "warm_child_operation_id": proof.OperationID,
			})})
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if errors.Is(err, registry.ErrGuestAuthorityRevoked) {
		return true, j.failBeforeDispatch(ctx, &Failure{"PERMISSION_DENIED", err.Error()})
	}
	if err != nil {
		return false, err
	}
	j.Op = op
	notifyPublished(ctx, op.MachineID, &child.Ready.Observation)
	return true, nil
}

// Resolve pre-upgrade user dispatches by receipt. They cannot publish a new
// warm execution or submit a replacement Fork after this upgrade.
func (j *Job) reconcileLegacyWarmCreate(ctx context.Context, launcher rt.NativeLauncher) error {
	child := *j.Intent.WarmFork
	control, ok := j.Runtime.(rt.NativeForkControl)
	if !ok || child.Fork.OperationID != j.Op.ID+"-warm" || !slices.Equal(child.Fork.Parameters.Children, []string{j.Binding.RuntimeName}) ||
		j.Binding.Status != "candidate" && j.Binding.Status != "unknown" || j.Binding.RuntimeInstanceObjectID != "" {
		j.Written = true
		return j.fail(ctx, registry.ErrStaleObservation)
	}
	receipt, target, ref, err := warmChildExecution(ctx, control, j.Binding.RuntimeBundleID, child, false)
	if err != nil {
		return err
	}
	if receipt.Phase == "NEW" {
		return j.awaitNativeRevision(ctx, receipt, nil)
	}
	if receipt.Phase != "" {
		done, err := retireWarmBinding(ctx, j.Binding, launcher, j.Runtime, target.OperationID, child.Target, ref)
		if err != nil {
			return err
		}
		if !done {
			return rt.ErrUnavailable
		}
	}
	return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone,
		Error: JSON(map[string]string{"code": "WARM_IDENTITY_UNPROVEN", "message": "unpublished warm Create retired during upgrade", "retry": "after_precondition"}),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation='' WHERE claimed_operation=?`, j.Op.ID)
			return err
		}})
}
