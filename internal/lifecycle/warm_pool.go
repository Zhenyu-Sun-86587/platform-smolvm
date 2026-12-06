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

	systemdebian "sandbox-platform/guest/templates/system-debian"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/templates"
)

type warmChild struct {
	NetworkPublished bool                 `json:"network_published,omitempty"`
	Target           rt.LaunchBinding     `json:"target"`
	Fork             rt.ForkSubmission    `json:"fork"`
	Ready            *rt.ForkChildWitness `json:"ready,omitempty"`
	Backend          string               `json:"selected_memory_fork_backend,omitempty"`
	Discard          bool                 `json:"discard,omitempty"`
	Retirement       *rt.ForkChildReceipt `json:"retirement,omitempty"`
}

var guestMachineID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// WarmPoolPrefix keeps the original profile hash stable across wire format changes.
func WarmPoolPrefix(installation string, profile config.WarmPoolProfile, route rt.BundleRoute, image string) string {
	return WarmPoolPrefixForNetwork(installation, profile, route, image, nil)
}

func WarmPoolPrefixForNetwork(installation string, profile config.WarmPoolProfile, route rt.BundleRoute, image string, network *rt.LaunchNetwork) string {
	return warmPoolPrefix(installation, profile, route, image, network, "")
}

// WarmPoolPrefix identifies inventory compatible with this Platform release.
func (e *Engine) WarmPoolPrefix(installation string, profile config.WarmPoolProfile, route rt.BundleRoute, image string, network *rt.LaunchNetwork) string {
	var digest string
	if e.GuestTools != nil {
		digest = e.GuestTools.Digest()
	}
	return warmPoolPrefix(installation, profile, route, image, network, digest)
}

func warmPoolPrefix(installation string, profile config.WarmPoolProfile, route rt.BundleRoute, image string, network *rt.LaunchNetwork, guestTools string) string {
	type legacyProfile struct {
		TemplateID, RuntimeInstanceID string
		CPUCount                      uint8
		MemoryMiB                     uint32
		MemoryForkProfile             string
	}
	key := JSON(struct {
		Installation, Image string
		Profile             legacyProfile
		Route               rt.BundleRoute
		Network             *rt.LaunchNetwork `json:",omitempty"`
		GuestTools          string            `json:",omitempty"`
	}{installation, image, legacyProfile(profile), route, network, guestTools})
	digest := sha256.Sum256(append([]byte("keyless-golden-v1\x00"), key...))
	return fmt.Sprintf("dfwarm-%x", digest[:12])
}

// WarmPoolTargets reads the same committed configuration as machine admission.
func (e *Engine) WarmPoolTargets(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) ([]config.WarmPoolTarget, int64, error) {
	var raw sql.NullString
	var revision int64
	if err := q.QueryRowContext(ctx, "SELECT json_extract(settings_json,'$.warm_pool'),COALESCE(json_extract(settings_json,'$.revision'),1) FROM meta WHERE id=1").Scan(&raw, &revision); err != nil {
		return nil, 0, err
	}
	if raw.Valid {
		var targets []config.WarmPoolTarget
		err := json.Unmarshal([]byte(raw.String), &targets)
		return targets, revision, err
	}
	targets := make([]config.WarmPoolTarget, 0, len(e.Config.WarmPool))
	for _, p := range e.Config.WarmPool {
		targets = append(targets, config.WarmPoolTarget{WarmPoolProfile: p, TargetReady: 1})
	}
	return targets, revision, nil
}

func warmSlotBase(prefix string, ordinal int) string {
	if ordinal == 0 {
		return prefix
	}
	return fmt.Sprintf("%s-slot%d", prefix, ordinal)
}

func (e *Engine) runWarmPool(ctx context.Context) {
	var warnAfter time.Time
	for ctx.Err() == nil {
		if err := e.maintainWarmPool(ctx); err != nil && ctx.Err() == nil && !time.Now().Before(warnAfter) {
			slog.Warn("warm pool reconciliation failed", "error", err)
			warnAfter = time.Now().Add(time.Minute)
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-e.warmPoolWake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

type WarmPoolFilter struct {
	TemplateID        string                  `json:"template_id,omitempty"`
	RuntimeInstanceID string                  `json:"runtime_instance_id,omitempty"`
	Profile           *config.WarmPoolProfile `json:"profile,omitempty"`
}

func (f WarmPoolFilter) matches(p config.WarmPoolProfile) bool {
	return (f.TemplateID == "" || p.TemplateID == f.TemplateID) &&
		(f.RuntimeInstanceID == "" || p.RuntimeInstanceID == f.RuntimeInstanceID) &&
		(f.Profile == nil || p == *f.Profile)
}

func (e *Engine) ApplyWarmPoolConfig() {
	e.warmPoolRetries.Clear()
	e.wakeWarmPool()
}

func (e *Engine) wakeWarmPool() {
	if e.warmPoolWake == nil {
		return
	}
	select {
	case e.warmPoolWake <- struct{}{}:
	default:
	}
}

// IsWarmPoolPaused reports whether an operator manually drained this profile.
func (e *Engine) IsWarmPoolPaused(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, profile config.WarmPoolProfile) (bool, error) {
	var paused bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM warm_pool_pauses WHERE profile=?)", string(JSON(profile))).Scan(&paused)
	return paused, err
}

func (e *Engine) TriggerWarmPool(ctx context.Context, filter WarmPoolFilter) (int, error) {
	return e.setWarmPoolPause(ctx, filter, false)
}

func (e *Engine) DrainWarmPool(ctx context.Context, filter WarmPoolFilter) (int, error) {
	return e.setWarmPoolPause(ctx, filter, true)
}

func (e *Engine) setWarmPoolPause(ctx context.Context, filter WarmPoolFilter, pause bool) (int, error) {
	var matched []config.WarmPoolProfile
	err := e.DB.Write(ctx, func(tx *sql.Tx) error {
		targets, _, err := e.WarmPoolTargets(ctx, tx)
		if err != nil {
			return err
		}
		var slots map[string]warmSlot
		if pause {
			slots, err = readWarmSlots(ctx, tx)
			if err != nil {
				return err
			}
		}
		for _, target := range targets {
			p := target.WarmPoolProfile
			if !filter.matches(p) {
				continue
			}
			matched = append(matched, p)
			if !pause {
				if _, err := tx.ExecContext(ctx, "DELETE FROM warm_pool_pauses WHERE profile=?", string(JSON(p))); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO warm_pool_pauses(profile) VALUES(?)", string(JSON(p))); err != nil {
				return err
			}
			var installation, image string
			if err := tx.QueryRowContext(ctx, "SELECT installation_id,image_digest FROM meta,templates WHERE meta.id=1 AND templates.id=?", p.TemplateID).Scan(&installation, &image); err != nil {
				return err
			}
			route, err := e.DB.GetRuntimeRoute(ctx, p.RuntimeInstanceID)
			if err != nil {
				return err
			}
			for _, slot := range slots {
				if slot.claim == "" && e.warmSlotMatchesProfile(slot, installation, p, route, image) {
					if _, err := tx.ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation=?,ready_incarnation=''
						WHERE name=? AND claimed_operation=''`, warmSlotDraining, slot.name); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if len(matched) > 0 {
		if !pause {
			for _, p := range matched {
				e.warmPoolRetries.Delete(p)
			}
		}
		e.wakeWarmPool()
	}
	return len(matched), nil
}

func (e *Engine) warmGolden(ctx context.Context, slot warmSlot, profile config.WarmPoolProfile, template registry.Template, route rt.BundleRoute) error {
	if slot.claim != "" {
		return nil
	}
	b := warmBinding(route, slot.name)
	adapter, err := e.ForBinding(b)
	if err != nil {
		return err
	}
	launcher, ok := adapter.(rt.NativeLauncher)
	if !ok {
		return rt.ErrUnsupported
	}
	if slot.launchJSON == "" {
		spec, err := templates.ReadWarmSpec(template)
		if err != nil {
			return err
		}
		return e.launchGolden(ctx, profile, template.ImageDigest, spec.RootGenerationID, b, launcher, slot.network)
	}
	originalRoute, launch, err := slot.originalLaunch()
	if err != nil || originalRoute != route || (launch.Parameters.Network == nil) != (slot.network == nil) ||
		slot.network != nil && *slot.network != *launch.Parameters.Network {
		return registry.ErrStaleObservation
	}
	// A completed launch receipt survives its VMM. A vacant source at the
	// published epoch can no longer serve its ready child or create another.
	actual, err := launcher.DiscoverLaunchBinding(ctx, slot.name)
	if err != nil {
		return err
	}
	if actual.InstanceID != launch.Expected.InstanceID {
		return registry.ErrStaleObservation
	}
	if actual.IncarnationID == nil && actual.ExecutionEpoch == launch.Expected.ExecutionEpoch+1 {
		return e.drainWarmSlot(ctx, slot)
	}
	if slot.childJSON.Valid {
		return e.reconcileWarmChild(ctx, slot, b, launcher, adapter, launch.Expected, profile)
	}
	ref, settled, err := warmLaunchReceipt(ctx, launcher, route.BundleID, launch, true)
	if err != nil || !settled {
		return err
	}
	if ref.IncarnationID == "" {
		return errors.Join(warmAbort(rt.Launch, launch.OperationID, nil), e.drainWarmSlot(ctx, slot))
	}
	if slot.guestID == "" {
		guest, ok := adapter.(rt.NativeGuestControl)
		if !ok {
			return rt.ErrUnsupported
		}
		slot.guestID, err = prepareGolden(ctx, guest, ref)
		if err != nil {
			return fmt.Errorf("prepare golden guest: %w", err)
		}
		if e.GuestTools != nil {
			b.RuntimeInstanceObjectID, b.IncarnationID, b.ExecutionEpoch = ref.InstanceID, ref.IncarnationID, ref.ExecutionEpoch
			b.PowerState = registry.PowerRunning
			if err := e.GuestTools.Install(ctx, adapter, b, context.Context.Err); err != nil {
				return fmt.Errorf("install golden guest CLI: %w", err)
			}
		}
		if _, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET guest_machine_id=? WHERE name=?`, slot.guestID, slot.name); err != nil {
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
		return errors.Join(warmAbort(rt.Standby, standby.OperationID, standby.Native.LastError), e.drainWarmSlot(ctx, slot))
	}
	return e.reserveWarmChild(ctx, slot.name, launcher, ref)
}

func warmAbort(kind, id string, detail *string) error {
	if detail != nil && *detail != "" {
		return fmt.Errorf("%s %s ABORTED: %s", kind, id, *detail)
	}
	return fmt.Errorf("%s %s ABORTED", kind, id)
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
` + systemdebian.RetireLegacyLogin + `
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

func (e *Engine) launchGolden(ctx context.Context, profile config.WarmPoolProfile, image, root string, b registry.Binding, launcher rt.NativeLauncher, network *rt.LaunchNetwork) error {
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
		Parameters: rt.LaunchParameters{Name: name, BootProfile: rt.SystemBootProfile, Init: "/sbin/init", Network: network,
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
	adapter rt.Adapter, source rt.LaunchBinding, profile config.WarmPoolProfile,
) error {
	var child warmChild
	if err := json.Unmarshal([]byte(slot.childJSON.String), &child); err != nil ||
		child.Fork.Expected.InstanceID != source.InstanceID || child.Fork.Expected.ExecutionEpoch != source.ExecutionEpoch+1 {
		return registry.ErrStaleObservation
	}
	if child.Discard {
		return e.releaseWarmChild(ctx, slot, b, launcher, adapter, child, false)
	}
	if child.Ready != nil {
		ref := child.Ready.Observation.Execution.ExecutionRef
		inventory, err := launcher.NativeInventory(ctx, ref)
		if err == nil && !validRunningInventory(inventory, ref, b.RuntimeBundleID) {
			err = registry.ErrStaleObservation
		}
		if err == nil {
			err = checkWarmNetwork(ctx, adapter, inventory, slot.network)
		}
		if err == nil {
			if slot.ready == ref.IncarnationID && child.NetworkPublished == (slot.network != nil) {
				return nil
			}
			child.NetworkPublished = slot.network != nil
			result, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET ready_incarnation=?,child_fork=?
				WHERE name=? AND child_fork=? AND claimed_operation=''`, ref.IncarnationID, string(JSON(child)), slot.name, slot.childJSON.String)
			return e.warmChildUpdated(profile, result, err, nil)
		}
		// Withdraw the exact witness atomically with the decision to clean up.
		// A concurrent successful Create has already removed child_fork.
		child.NetworkPublished = false
		child.Discard = !errors.Is(err, rt.ErrUnavailable) && ctx.Err() == nil
		result, writeErr := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET ready_incarnation='',child_fork=? WHERE name=? AND child_fork=? AND claimed_operation=''`, string(JSON(child)), slot.name, slot.childJSON.String)
		return e.warmChildUpdated(profile, result, writeErr, fmt.Errorf("check warm child inventory: %w", err))
	}
	receipt, err := child.reconcile(ctx, adapter, b.RuntimeBundleID, true)
	if err != nil || receipt.Phase == "NEW" {
		return err
	}
	target := receipt.Fork.Children[0]
	if target.Phase == "ABORTED" {
		child.Discard, child.Retirement = true, &target
		result, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET child_fork=? WHERE name=? AND child_fork=? AND claimed_operation=''`, string(JSON(child)), slot.name, slot.childJSON.String)
		detail := receipt.Fork.Error
		if target.AdmissionError != "" {
			detail = &target.AdmissionError
		}
		return e.warmChildUpdated(profile, result, err, warmAbort("fork child", target.OperationID, detail))
	}
	b.RuntimeName = target.Name
	proofs, err := forkChildWitnesses(receipt)
	if err != nil {
		return err
	}
	proof := proofs[0]
	_, disks, proofErr := forkChildObservation(b, child.Fork.Expected, target, proof)
	child.Ready, child.Discard = nil, proofErr != nil || !validWarmIdentity(proof.GuestIdentity, slot.guestID, disks)
	if child.Discard {
		child.Retirement = &target
	}
	var ready string
	if !child.Discard {
		if err := checkWarmNetwork(ctx, adapter, proof.VerifiedInventory(), slot.network); err != nil {
			return err
		}
		child.NetworkPublished = slot.network != nil
		ready = proof.Execution.IncarnationID
		child.Ready = &rt.ForkChildWitness{OperationID: target.OperationID, Observation: *proof}
		child.Backend = receipt.Fork.SelectedMemoryForkBackend
	}
	result, err := e.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET ready_incarnation=?,child_fork=?,
		ready_proof=json_object('preparation_ms',max(0,cast(unixepoch('subsec')*1000-preparation_started_ms as integer)))
		WHERE name=? AND child_fork=? AND claimed_operation=''`, ready, string(JSON(child)), slot.name, slot.childJSON.String)
	if child.Discard {
		proofErr = errors.Join(fmt.Errorf("fork child %s failed readiness checks", target.OperationID), proofErr)
	}
	return e.warmChildUpdated(profile, result, err, proofErr)
}

// A claim or drain can win the compare-and-swap. Only a committed child
// transition counts as a new failure or a successful publication.
func (e *Engine) warmChildUpdated(profile config.WarmPoolProfile, result sql.Result, err, failure error) error {
	if err != nil {
		return errors.Join(err, failure)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 0 {
		return err
	}
	if failure == nil {
		e.warmPoolRetries.Delete(profile)
	}
	return failure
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

func (e *Engine) ClaimWarmCreate(ctx context.Context, tx *sql.Tx, op *registry.Operation, route rt.BundleRoute, hostBoot string, sizePolicy registry.WarmSizePolicy) (registry.TransitionRequest, error) {
	var request Create
	if err := json.Unmarshal(op.Request, &request); err != nil {
		return registry.TransitionRequest{}, err
	}
	profile := config.WarmPoolProfile{TemplateID: request.TemplateID, RuntimeInstanceID: route.InstanceID,
		CPUCount: request.Resources.CPUs, MemoryMiB: request.Resources.Memory, MemoryForkProfile: request.launchMemoryProfile()}
	env := request.Environment
	if request.BootMode != rt.BootSystem || request.ColdStart || !request.Start || !eligibleWarmNetwork(request.Network) || request.LiveComputeGrowth ||
		env != nil && (len(env.Env) != 0 || len(env.Bindings) != 0) {
		return registry.TransitionRequest{}, nil
	}
	targets, _, err := e.WarmPoolTargets(ctx, tx)
	if err != nil {
		return registry.TransitionRequest{}, err
	}
	if sizePolicy == registry.WarmSizeIfUnconfigured {
		defaults, err := registry.OrganizationDefaultsTx(ctx, tx, op.OrganizationID)
		if err != nil {
			return registry.TransitionRequest{}, err
		}
		if defaults.CPUCount != nil || defaults.MemoryMiB != nil {
			sizePolicy = registry.WarmSizeExact
		}
	}
	var candidates []config.WarmPoolTarget
	for _, target := range targets {
		p := target.WarmPoolProfile
		if target.TargetReady == 0 || p.TemplateID != profile.TemplateID || p.RuntimeInstanceID != profile.RuntimeInstanceID ||
			p.MemoryForkProfile != profile.MemoryForkProfile {
			continue
		}
		if sizePolicy == registry.WarmSizeExact && p != profile || sizePolicy == registry.WarmSizeWithinRequest &&
			(p.CPUCount > profile.CPUCount || p.MemoryMiB > profile.MemoryMiB) {
			continue
		}
		paused, err := e.IsWarmPoolPaused(ctx, tx, p)
		if err != nil {
			return registry.TransitionRequest{}, err
		}
		if !paused {
			candidates = append(candidates, target)
		}
	}
	if len(candidates) == 0 {
		return registry.TransitionRequest{}, nil
	}
	var image, installation, generation, raw string
	err = tx.QueryRowContext(ctx, `SELECT t.image_digest,m.installation_id,
		COALESCE(CASE WHEN ? THEN json_extract(t.spec_json,'$.root_generation_id') ELSE a.local_generation_id END,'')
		FROM templates t JOIN meta m ON m.id=1 LEFT JOIN artifact_placements a ON a.runtime_instance_id=?
		AND a.content_digest=t.image_digest WHERE t.id=?
		AND NOT EXISTS (SELECT 1 FROM environment_entries WHERE organization_id=? AND scope='global')`,
		route.Owner() == registry.LocalWorkerID, route.InstanceID, profile.TemplateID, op.OrganizationID).Scan(&image, &installation, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.TransitionRequest{}, nil
	}
	if err != nil {
		return registry.TransitionRequest{}, err
	}
	var networkJSON any
	if request.Network != nil {
		networkJSON = string(JSON(request.Network))
	}
	const claimReady = `WITH ready AS MATERIALIZED (
		SELECT name,child_fork FROM warm_pool_slots WHERE (name=?1 OR name GLOB (?1||'-[1-9]*'))
		AND claimed_operation='' AND ready_incarnation<>''
		AND json_extract(child_fork,'$.ready.observation.execution.incarnation_id')=ready_incarnation
		AND (?3='' OR json_extract(child_fork,'$.ready.observation.execution.host_boot_id')=?3)
		AND json_extract(launch_json,'$.parameters.disks[0].generation_id')=?2
		AND ((?4 IS NULL AND json_extract(launch_json,'$.parameters.network') IS NULL) OR (
			json_extract(child_fork,'$.network_published')=1
			AND json_extract(launch_json,'$.parameters.network.network_id')=json_extract(?4,'$.network_id')
			AND json_extract(launch_json,'$.parameters.network.mode')=json_extract(?4,'$.mode')
			AND json_extract(launch_json,'$.parameters.network.route_domain_id')=json_extract(?4,'$.route_domain_id')
			AND json_extract(launch_json,'$.parameters.network.cidr')=json_extract(?4,'$.cidr')))
		ORDER BY name LIMIT 1
	) UPDATE warm_pool_slots SET child_fork=NULL,ready_incarnation='',preparation_started_ms=unixepoch()*1000 WHERE name=(SELECT name FROM ready)
		RETURNING (SELECT child_fork FROM ready)`
	for _, target := range candidates {
		base := e.WarmPoolPrefix(installation, target.WarmPoolProfile, route, image, request.Network)
		for i := 0; i < target.TargetReady; i++ {
			err = tx.QueryRowContext(ctx, claimReady, warmSlotBase(base, i), generation, hostBoot, networkJSON).Scan(&raw)
			if !errors.Is(err, sql.ErrNoRows) {
				break
			}
		}
		if err == nil {
			if profile != target.WarmPoolProfile {
				request.Resources.CPUs, request.Resources.Memory = target.CPUCount, target.MemoryMiB
				op.Request = JSON(request)
			}
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return registry.TransitionRequest{}, err
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return registry.TransitionRequest{}, nil
	}
	var child warmChild
	if err := json.Unmarshal([]byte(raw), &child); err != nil {
		return registry.TransitionRequest{}, err
	}
	name, proof := child.Fork.Parameters.Children[0], child.Ready.Observation
	inventory := proof.VerifiedInventory()
	ref := inventory.Execution.ExecutionRef
	x := runningForkObservation(warmBinding(route, name), ref, inventory, inventory.ForkEvidence())
	x.Native.VerifiedLaunch = true
	if e.GuestTools != nil {
		x.GuestManagementEvidence = JSON(nativeSSHEvidence{Execution: ref, GuestToolsDigest: e.GuestTools.Digest()})
	}
	if request.Network != nil {
		x.Native.NetworkIdentity = "published"
	}
	return registry.TransitionRequest{State: registry.Succeeded, Stage: warmCreateStage,
		Observation: &x, Effect: registry.EffectApplied, PromoteBinding: true, WarmRuntimeName: name,
		DesiredPower: "running", Result: JSON(map[string]any{
			"machine_id": op.MachineID, "boot_mode": rt.BootSystem, "execution_epoch": ref.ExecutionEpoch,
			"launch_path": "warm_pool", "selected_memory_fork_backend": child.Backend,
			"guest_machine_id": proof.GuestIdentity.MachineID, "hostname": proof.GuestIdentity.Hostname,
			"warm_fork_operation_id": child.Fork.OperationID, "warm_child_operation_id": child.Ready.OperationID,
		})}, nil
}

// Resolve pre-upgrade user dispatches by receipt. They cannot publish a new
// warm execution or submit a replacement Fork after this upgrade.
func (j *Job) retireUnpublishedWarmCreate(ctx context.Context, launcher rt.NativeLauncher) error {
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

func (j *Job) publishOrganizationWarmCreate(ctx context.Context) error {
	admission := j.Intent.WarmAdmission
	observation := admission.Observation
	observation.Native = &admission.Native
	observation.ExpectedExecutionEpoch = &j.Binding.ExecutionEpoch
	if j.Binding.ExecutionEpoch != 0 || observation.Native.PowerState != registry.PowerRunning ||
		!observation.Native.VerifiedLaunch || j.Binding.Status != "candidate" {
		return j.fail(ctx, registry.ErrStaleObservation)
	}
	policy, err := j.DB.MachineNetworkPolicy(ctx, j.Op.MachineID)
	if err != nil {
		return err
	}
	desired := policy.RuntimePolicy()
	worker := workerclient.MembershipForAdapter(j.Runtime, j.Binding.RuntimeBundleID)
	if desired == nil || worker == nil {
		return j.fail(ctx, rt.ErrUnsupported)
	}
	if err := j.DB.CheckGuestDispatch(ctx, j.Op.ID); err != nil {
		return err
	}
	execution := observation.Native.Execution
	scope := workerclient.Execution{InstanceID: execution.InstanceID, IncarnationID: execution.IncarnationID, Epoch: execution.ExecutionEpoch}
	receipt, err := worker.ApplyMachineNetworkMembership(ctx, workerclient.NetworkMembershipRequest{Expected: scope, Membership: *desired})
	if err != nil {
		// The stock reservation and exact execution remain durable across retries.
		return err
	}
	if receipt.PolicyRevision != desired.PolicyRevision || receipt.Isolated != desired.Isolated || !slices.Equal(receipt.Networks, desired.Networks) {
		return registry.ErrStaleObservation
	}
	if observation.Native.NetworkIdentity == "published" {
		// A stock Fork has no launch hostname for Worker DNS to inherit.
		// Set the user-visible name only after the organization policy is in place.
		dns := workerclient.PrivateDNSForAdapter(j.Runtime, j.Binding.RuntimeBundleID)
		if dns == nil {
			return j.fail(ctx, rt.ErrUnsupported)
		}
		name := privateMachineDNSName(j.Op.MachineName)
		named, err := dns.SetPrivateMachineDNS(ctx, workerclient.PrivateDNSRequest{Expected: scope, Name: name})
		if err != nil {
			return err
		}
		if named.Name != name {
			return registry.ErrStaleObservation
		}
	}
	if err := j.DB.CheckGuestDispatch(ctx, j.Op.ID); err != nil {
		return err
	}
	observation.Native.InitialNetworkPolicy = desired
	return j.Done(ctx, registry.TransitionRequest{
		Observation: &observation, Result: admission.Result, PromoteBinding: true,
		Effect: registry.EffectApplied, DesiredPower: "running",
	})
}
