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
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/templates"
)

type warmChild struct {
	Target  rt.LaunchBinding     `json:"target"`
	Fork    rt.ForkSubmission    `json:"fork"`
	Ready   *rt.ForkChildWitness `json:"ready,omitempty"`
	Backend string               `json:"selected_memory_fork_backend,omitempty"`
	Discard bool                 `json:"discard,omitempty"`
}

var guestMachineID = regexp.MustCompile(`^[0-9a-f]{32}$`)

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
	for ctx.Err() == nil {
		if err := e.maintainWarmPool(ctx); err != nil && ctx.Err() == nil {
			slog.Debug("warm pool awaiting reconciliation", "error", err)
		}
		_ = after(time.Now().Add(time.Second))(ctx)
	}
}

func (e *Engine) warmGolden(ctx context.Context, slot warmSlot, profile config.WarmPoolProfile, template registry.Template, route rt.BundleRoute) error {
	if slot.claim != "" {
		return nil
	}
	name := slot.name
	b := warmBinding(route, name)
	adapter, err := e.ForBinding(b)
	if err != nil {
		return err
	}
	launcher, ok := adapter.(rt.NativeLauncher)
	if !ok {
		return rt.ErrUnsupported
	}
	if slot.launchJSON == "" {
		spec, err := templates.ReadSpec(template)
		if err != nil {
			return err
		}
		if spec.BootMode != rt.BootSystem || !spec.ManagedSSH || spec.DesktopProfile != "" || template.GuestRelease != rt.SystemBootProfile {
			return rt.ErrUnsupported
		}
		return e.launchGolden(ctx, profile, template.ImageDigest, spec.RootGenerationID, b, launcher)
	}
	originalRoute, launch, err := slot.originalLaunch()
	if err != nil || originalRoute != route {
		return registry.ErrStaleObservation
	}
	if slot.childJSON.Valid {
		return e.reconcileWarmChild(ctx, slot, b, launcher, adapter, launch.Expected)
	}
	ref, settled, err := warmLaunchReceipt(ctx, launcher, route.BundleID, launch, true)
	if err != nil || !settled {
		return err
	}
	if ref.IncarnationID == "" {
		return e.drainWarmSlot(ctx, slot)
	}
	if slot.guestID == "" {
		guest, ok := adapter.(rt.NativeGuestControl)
		if !ok {
			return rt.ErrUnsupported
		}
		slot.guestID, err = prepareGolden(ctx, guest, ref)
		if err != nil {
			return err
		}
		if _, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET guest_machine_id=? WHERE name=?`, slot.guestID, name); err != nil {
			return err
		}
	}
	request := rt.NativeSubmission{OperationID: launch.OperationID + "-standby", Expected: ref,
		Kind: rt.Standby, Parameters: rt.NativeParameters{Mode: "managed"}}
	request.RequestDigest = sha256JSON(request)
	standby, err := reconcilePrivatePower(ctx, launcher, request, route.BundleID)
	if err != nil || standby.Phase == "NEW" {
		return err
	}
	if standby.Phase == "ABORTED" {
		return e.drainWarmSlot(ctx, slot)
	}
	return e.reserveWarmChild(ctx, slot.name, launcher, ref)
}

func reconcilePrivatePower(ctx context.Context, control rt.NativeControl, request rt.NativeSubmission, bundle string) (rt.OperationReceipt, error) {
	receipt, err := control.QueryOperation(ctx, request.OperationID)
	if launchReceiptMissing(err) {
		receipt, err = control.SubmitNative(ctx, request)
	}
	if err == nil && (checkedPowerReceipt(receipt, request, bundle) != nil || receipt.Native.Mode != "managed") {
		err = registry.ErrStaleObservation
	}
	return receipt, err
}

func prepareGolden(ctx context.Context, guest rt.NativeGuestControl, ref rt.ExecutionRef) (string, error) {
	result, err := guest.GuestExec(ctx, ref, rt.ExecRequest{Cwd: "/", Command: []string{"/bin/sh", "-eu", "-c", `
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
exec /usr/sbin/smolvm-identity-helper --prepare-warm`}, TimeoutSeconds: 80})
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(result.Stdout))
	if result.ExitCode != 0 || !guestMachineID.MatchString(id) || id == strings.Repeat("0", 32) {
		return "", registry.ErrStaleObservation
	}
	return id, nil
}

func (e *Engine) launchGolden(ctx context.Context, profile config.WarmPoolProfile, image, root string, b registry.Binding, launcher rt.NativeLauncher) error {
	name := b.RuntimeName
	binding, err := launcher.DiscoverLaunchBinding(ctx, name)
	if err != nil {
		return err
	}
	if binding.IncarnationID != nil {
		return registry.ErrStaleObservation
	}
	if b.WorkerID != registry.LocalWorkerID {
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
		VALUES(?,?,?,cast(unixepoch('subsec')*1000 as integer)) ON CONFLICT(name) DO NOTHING`, name, string(JSON(b.BundleRoute())), string(JSON(launch)))
	return err
}

func warmBinding(route rt.BundleRoute, name string) registry.Binding {
	return registry.Binding{WorkerID: route.Owner(), RuntimeInstanceID: route.InstanceID, LocalInstanceID: route.LocalID(),
		RuntimeBundleID: route.BundleID, RuntimeName: name}
}

func (e *Engine) reserveWarmChild(ctx context.Context, slot string, launcher rt.NativeLauncher, golden rt.ExecutionRef) error {
	id, err := registry.NewID("warm_")
	if err != nil {
		return err
	}
	name := "dfwchild-" + strings.TrimPrefix(id, "warm_")
	target, err := launcher.DiscoverLaunchBinding(ctx, name)
	if err != nil {
		return err
	}
	fork := rt.ForkSubmission{OperationID: id, Kind: rt.IndependentFork, Expected: golden}
	fork.Parameters.Children, fork.Parameters.MemoryForkBackend = []string{name}, "auto"
	fork.RequestDigest = nativeForkDigest(fork)
	_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=?,preparation_started_ms=unixepoch('subsec')*1000
		WHERE name=? AND claimed_operation='' AND child_fork IS NULL`, string(JSON(warmChild{Target: target, Fork: fork})), slot)
	return err
}

func (e *Engine) reconcileWarmChild(ctx context.Context, slot warmSlot, b registry.Binding, launcher rt.NativeLauncher,
	adapter rt.Adapter, source rt.LaunchBinding,
) error {
	var child warmChild
	if err := json.Unmarshal([]byte(slot.childJSON.String), &child); err != nil ||
		child.Fork.Expected.InstanceID != source.InstanceID || child.Fork.Expected.ExecutionEpoch != source.ExecutionEpoch+1 {
		return registry.ErrStaleObservation
	}
	if slot.ready != "" {
		ref := child.Ready.Observation.Execution.ExecutionRef
		inventory, err := launcher.NativeInventory(ctx, ref)
		if err == nil && validRunningInventory(inventory, ref, b.RuntimeBundleID) {
			return nil
		}
		_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET ready_incarnation='' WHERE name=? AND child_fork=?`,
			slot.name, slot.childJSON.String)
		return err
	}
	receipt, err := child.reconcile(ctx, adapter, b.RuntimeBundleID, !child.Discard)
	if err != nil || receipt.Phase == "NEW" {
		return err
	}
	if child.Discard || receipt.Phase == "" || receipt.Fork.Children[0].Phase == "ABORTED" {
		finalized, err := child.retire(ctx, b, launcher, adapter, receipt)
		if err != nil || !finalized {
			return err
		}
		_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=NULL WHERE name=? AND child_fork=?`, slot.name, slot.childJSON.String)
		return err
	}
	target := receipt.Fork.Children[0]
	b.RuntimeName = target.Name
	proofs, err := forkWitnesses(ctx, adapter.(rt.NativeForkControl), receipt, true)
	var fault *workerclient.Fault
	if err != nil && (!errors.As(err, &fault) || fault.Code != "E_FENCE_UNPROVEN") {
		return err
	}
	proof := proofs[0]
	_, disks, proofErr := forkChildObservation(b, child.Fork.Expected, target, proof)
	child.Ready, child.Discard = nil, proofErr != nil || !validWarmIdentity(proof.GuestIdentity, slot.guestID, disks)
	var ready string
	if !child.Discard {
		ready = proof.Execution.IncarnationID
		child.Ready = &rt.ForkChildWitness{OperationID: target.OperationID, Observation: *proof}
		child.Backend = receipt.Fork.SelectedMemoryForkBackend
	}
	_, err = e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET ready_incarnation=?,child_fork=?,
		ready_proof=json_object('preparation_ms',max(0,cast(unixepoch('subsec')*1000-preparation_started_ms as integer)))
		WHERE name=? AND child_fork=? AND claimed_operation=''`, ready, string(JSON(child)), slot.name, slot.childJSON.String)
	return err
}

func validWarmIdentity(identity *rt.GuestIdentity, goldenIdentity string, disks []rt.ForkDiskEvidence) bool {
	return identity != nil && identity.Hostname != "" && guestMachineID.MatchString(identity.MachineID) &&
		identity.MachineID != goldenIdentity && identity.MachineID != strings.Repeat("0", 32) && goldenIdentity != "" &&
		len(disks) == 1 && disks[0].Role == "root" && !disks[0].ReadOnly && identity.SourceVolumeID != "" &&
		disks[0].VolumeID != identity.SourceVolumeID && identity.SourceHead != "" && identity.NextSourceHead != "" &&
		disks[0].WritableHeadID != identity.SourceHead && disks[0].WritableHeadID != identity.NextSourceHead
}

func (child warmChild) reconcile(ctx context.Context, adapter rt.Adapter, bundle string, submit bool) (rt.OperationReceipt, error) {
	control, ok := adapter.(rt.NativeForkControl)
	fork := child.Fork
	if !ok {
		return rt.OperationReceipt{}, rt.ErrUnsupported
	}
	if len(fork.Parameters.Children) != 1 || fork.Kind != rt.IndependentFork || fork.RequestDigest != nativeForkDigest(fork) ||
		child.Target.InstanceID == "" || child.Target.IncarnationID != nil || child.Target.ExecutionEpoch != 0 {
		return rt.OperationReceipt{}, registry.ErrStaleObservation
	}
	r, err := control.QueryOperation(ctx, fork.OperationID)
	if launchReceiptMissing(err) {
		if !submit {
			return rt.OperationReceipt{}, nil
		}
		r, err = control.SubmitFork(ctx, fork)
	}
	if err != nil {
		return r, err
	}
	if !receiptMatches(r, fork.OperationID, fork.Kind, fork.RequestDigest, bundle, fork.Expected.InstanceID,
		fork.Expected.ExecutionEpoch, &fork.Expected.IncarnationID) || r.Fork == nil || len(r.Fork.Children) != 1 ||
		r.Fork.OriginalSourceDisposition != "STANDBY" {
		return r, registry.ErrStaleObservation
	}
	target := r.Fork.Children[0]
	if target.Name != fork.Parameters.Children[0] || target.InstanceID != child.Target.InstanceID || target.OperationID == "" {
		return r, registry.ErrStaleObservation
	}
	switch {
	case r.Phase == "NEW":
	case target.Phase == "ABORTED" && (r.Phase == "ABORTED" || r.Fork.SourceReleased):
	case r.Phase == "COMPLETED" && r.Fork.SourceReleased && target.Phase == "COMPLETED" && target.IncarnationID != nil &&
		*target.IncarnationID != "" && *target.IncarnationID != fork.Expected.IncarnationID && target.ExecutionEpoch == child.Target.ExecutionEpoch+1 && !target.HasProductVolumes:
	default:
		return r, registry.ErrStaleObservation
	}
	return r, nil
}

func (j *Job) claimWarmChild(ctx context.Context, request Create, root string) (bool, error) {
	route := j.Binding.BundleRoute()
	profile := config.WarmPoolProfile{TemplateID: request.TemplateID, RuntimeInstanceID: route.InstanceID,
		CPUCount: request.Resources.CPUs, MemoryMiB: request.Resources.Memory, MemoryForkProfile: request.MemoryForkProfile}
	if j.Op.Kind != "create" || j.Op.State != registry.Queued || request.ColdStart || !request.Start ||
		request.Network != nil || request.LiveComputeGrowth || !slices.Contains(j.Config.WarmPool, profile) {
		return false, nil
	}
	var observation registry.Observation
	var op registry.Operation
	err := j.DB.Write(ctx, func(tx *sql.Tx) error {
		var image, installation, generation, raw string
		err := tx.QueryRowContext(ctx, `SELECT t.image_digest,m.installation_id,COALESCE(a.local_generation_id,'')
			FROM templates t JOIN meta m ON m.id=1 LEFT JOIN artifact_placements a ON a.runtime_instance_id=?
			AND a.content_digest=t.image_digest WHERE t.id=? AND m.maintenance=0 AND m.control_epoch=?`,
			route.InstanceID, profile.TemplateID, j.Op.ControlEpoch).Scan(&image, &installation, &generation)
		if err != nil {
			return err
		}
		if route.Owner() == registry.LocalWorkerID {
			generation = root
		}
		base := warmName(installation, profile, route, image)
		err = tx.QueryRowContext(ctx, `WITH ready AS MATERIALIZED (
			SELECT name,child_fork FROM warm_pool_slots WHERE (name=?1 OR name GLOB (?1||'-[1-9]*'))
			AND claimed_operation='' AND ready_incarnation<>''
			AND json_extract(child_fork,'$.ready.observation.execution.incarnation_id')=ready_incarnation
			AND json_extract(launch_json,'$.parameters.disks[0].generation_id')=?2
			AND NOT EXISTS (SELECT 1 FROM volume_attachments WHERE machine_id=?3 AND state='reserved')
			ORDER BY name LIMIT 1
		) UPDATE warm_pool_slots SET child_fork=NULL,ready_incarnation='' WHERE name=(SELECT name FROM ready)
			RETURNING (SELECT child_fork FROM ready)`, base, generation, j.Op.MachineID).Scan(&raw)
		if err != nil {
			return err
		}
		var child warmChild
		if err := json.Unmarshal([]byte(raw), &child); err != nil {
			return err
		}
		if err := registry.CheckGuestDispatch(ctx, tx, j.Op.ID); err != nil {
			return err
		}
		proof := child.Ready.Observation
		inventory := proof.VerifiedInventory()
		ref := inventory.Execution.ExecutionRef
		observation = runningForkObservation(j.Binding, ref, inventory, inventory.ForkEvidence())
		observation.Native.VerifiedLaunch, observation.Native.StopBarrier = true, &inventory.Inventory.StopBarrier
		op, err = j.DB.TransitionTx(ctx, tx, j.Op.ID, registry.TransitionRequest{State: registry.Succeeded, Stage: "completed",
			ExpectedVersion: j.Op.Version, Observation: &observation, Effect: registry.EffectApplied, PromoteBinding: true,
			WarmRuntimeName: child.Fork.Parameters.Children[0],
			DesiredPower:    "running", Result: JSON(map[string]any{
				"machine_id": j.Op.MachineID, "boot_mode": rt.BootSystem, "execution_epoch": ref.ExecutionEpoch,
				"launch_path": "warm_pool", "selected_memory_fork_backend": child.Backend,
				"guest_machine_id": proof.GuestIdentity.MachineID, "hostname": proof.GuestIdentity.Hostname,
				"warm_fork_operation_id": child.Fork.OperationID, "warm_child_operation_id": child.Ready.OperationID,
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
	notifyPublished(ctx, op.MachineID, &observation)
	return true, nil
}

// Resolve pre-upgrade user dispatches by receipt. They cannot publish a new
// warm execution or submit a replacement Fork after this upgrade.
func (j *Job) reconcileLegacyWarmCreate(ctx context.Context, launcher rt.NativeLauncher) error {
	child := *j.Intent.WarmFork
	if child.Fork.OperationID != j.Op.ID+"-warm" || !slices.Equal(child.Fork.Parameters.Children, []string{j.Binding.RuntimeName}) ||
		j.Binding.Status != "candidate" && j.Binding.Status != "unknown" || j.Binding.RuntimeInstanceObjectID != "" {
		j.Written = true
		return j.fail(ctx, registry.ErrStaleObservation)
	}
	receipt, err := child.reconcile(ctx, j.Runtime, j.Binding.RuntimeBundleID, false)
	if err != nil {
		return err
	}
	if receipt.Phase == "NEW" {
		return j.awaitNativeRevision(ctx, receipt, nil)
	}
	done, err := child.retire(ctx, j.Binding, launcher, j.Runtime, receipt)
	if err != nil {
		return err
	}
	if !done {
		return rt.ErrUnavailable
	}
	return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone,
		Error: JSON(map[string]string{"code": "WARM_IDENTITY_UNPROVEN", "message": "unpublished warm Create retired during upgrade", "retry": "after_precondition"}),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=CASE WHEN guest_machine_id<>'' AND ready_proof IS NULL THEN '@draining' ELSE '' END WHERE claimed_operation=?`, j.Op.ID)
			return err
		}})
}
