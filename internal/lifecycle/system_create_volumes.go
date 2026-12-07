package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/volumes"
)

type createVolumeIntent struct {
	Binding  rt.LaunchBinding            `json:"binding"`
	Items    []rt.CreateVolumeAttachment `json:"items"`
	Attached int                         `json:"attached"`
	Pending  *rt.VolumeMutation          `json:"pending,omitempty"`
	Failure  *Failure                    `json:"failure,omitempty"`
}

func createVolumeSlot(operation string, index int) (attachment, device string) {
	return fmt.Sprintf("vatt_%s-create-%02d", strings.TrimPrefix(operation, "op_"), index), fmt.Sprintf("data-%02d", index)
}

func (j *Job) attachCreateVolumes(ctx context.Context, input []rt.CreateVolumeAttachment, binding rt.LaunchBinding) (bool, error) {
	control, ok := j.Runtime.(rt.VolumeControl)
	if !ok {
		return false, j.failBeforeDispatch(ctx, rt.ErrUnsupported)
	}
	plan := j.Intent.CreateVolumes
	if plan == nil {
		plan = &createVolumeIntent{Items: input, Binding: binding}
		j.Intent.CreateVolumes = plan
		if err := j.Stage(ctx, "create_volume_attachments", "stopped"); err != nil {
			return false, err
		}
	}
	if !slices.Equal(plan.Items, input) || plan.Binding.InstanceID != binding.InstanceID || plan.Binding.ExecutionEpoch != binding.ExecutionEpoch ||
		binding.IncarnationID != nil || plan.Attached < 0 || plan.Attached > len(plan.Items) {
		j.Written = true
		return false, j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the create operation no longer has the stopped volume consumer it selected"})
	}
	if plan.Failure != nil {
		return false, j.undoCreateVolumes(ctx, control)
	}
	for plan.Attached < len(plan.Items) {
		if err := j.changeCreateVolume(ctx, control, plan.Attached, false); err != nil {
			if workerclient.RetryDelivery(err) {
				return false, j.AwaitWorkerChange(ctx, rt.OperationChange{}, err)
			}
			return false, j.abortCreateVolumes(ctx, control, err)
		}
	}
	return true, nil
}

func (j *Job) abortCreateVolumes(ctx context.Context, control rt.VolumeControl, err error) error {
	plan := j.Intent.CreateVolumes
	if plan.Failure == nil {
		plan.Failure = &Failure{Code: operationFailureCode(err), Message: err.Error()}
		plan.Pending = nil
		if stageErr := j.Stage(ctx, "create_volume_cleanup", "stopped"); stageErr != nil {
			return stageErr
		}
	}
	return j.undoCreateVolumes(ctx, control)
}

func (j *Job) undoCreateVolumes(ctx context.Context, control rt.VolumeControl) error {
	plan := j.Intent.CreateVolumes
	for plan.Attached > 0 {
		if err := j.changeCreateVolume(ctx, control, plan.Attached-1, true); err != nil {
			if workerclient.RetryDelivery(err) {
				return j.AwaitWorkerChange(ctx, rt.OperationChange{}, err)
			}
			j.Written = true
			return j.fail(ctx, fmt.Errorf("could not release volume after %s: %w", plan.Failure.Message, err))
		}
	}
	j.Written = false
	return j.fail(ctx, plan.Failure)
}

func (j *Job) changeCreateVolume(ctx context.Context, control rt.VolumeControl, index int, detach bool) error {
	plan := j.Intent.CreateVolumes
	item := plan.Items[index]
	if err := volumes.HasClaim(ctx, j.DB.ReadDB(), j.Op.ID, item.VolumeID); err != nil {
		return err
	}
	record, err := volumes.Get(ctx, j.DB.ReadDB(), j.Op.PrincipalID, item.VolumeID)
	if err != nil {
		return err
	}
	if record.RuntimeInstanceID != j.Binding.RuntimeInstanceID || record.RuntimeBundleID != j.Binding.RuntimeBundleID {
		return registry.ErrConflict
	}
	attachment, device := createVolumeSlot(j.Op.ID, index)
	action := "attach"
	if detach {
		action = "detach"
	}
	if plan.Pending == nil {
		current, err := control.ObserveVolume(ctx, item.VolumeID, j.Op.PrincipalID)
		if err != nil {
			return err
		}
		if current.State == "changing" {
			return rt.ErrUnavailable
		}
		if current.State != "available" || current.Lifecycle != "persistent" || current.Revision < 1 {
			return &Failure{"VOLUME_UNAVAILABLE", "the requested independent volume is no longer available"}
		}
		cmd := nodeproto.VolumeCommand{Action: action, AttachmentID: attachment,
			InstanceID: plan.Binding.InstanceID, ExecutionEpoch: &plan.Binding.ExecutionEpoch}
		if !detach {
			cmd.DeviceKey, cmd.Mode, cmd.ForkPolicy, cmd.CapturePolicy = device, item.Mode, "clone", "include"
			if item.Mode == "ro" {
				cmd.ForkPolicy = "reject"
			}
		}
		key := fmt.Sprintf("%s-%s-%02d", j.Op.ID, action, index)
		plan.Pending = &rt.VolumeMutation{OperationID: key, VolumeID: item.VolumeID, OwnerID: j.Op.PrincipalID,
			ExpectedRevision: current.Revision, RequestDigest: sha256JSON(cmd), Command: JSON(cmd)}
		if err := j.Stage(ctx, j.Intent.Stage, "stopped"); err != nil {
			return err
		}
	}
	receipt, err := control.ApplyVolume(ctx, *plan.Pending)
	if err != nil {
		var fault *rt.Error
		if errors.As(err, &fault) && fault.NativeCode == "E_VOLUME_BUSY" {
			return &Failure{"VOLUME_BUSY", "detach the original volume before creating the machine"}
		}
		return err
	}
	observation := receipt.Volume
	if receipt.OperationID != plan.Pending.OperationID || observation.ID != item.VolumeID || observation.OwnerID != j.Op.PrincipalID ||
		observation.BundleDigest != j.Binding.RuntimeBundleID || observation.Revision <= plan.Pending.ExpectedRevision {
		return rt.ErrUncertain
	}
	lease := slices.IndexFunc(observation.Attachments, func(a rt.VolumeAttachment) bool { return a.ID == attachment })
	if detach && lease != -1 || !detach && (lease == -1 || observation.Attachments[lease].InstanceID != plan.Binding.InstanceID ||
		observation.Attachments[lease].Mode != item.Mode || observation.Attachments[lease].DeviceKey != device || observation.Attachments[lease].State != "reserved") {
		return rt.ErrUncertain
	}
	plan.Attached = index
	if !detach {
		plan.Attached++
	}
	plan.Pending = nil
	return j.StageApply(ctx, j.Intent.Stage, "stopped", func(ctx context.Context, tx *sql.Tx) error {
		if err := volumes.Apply(ctx, tx, record.VolumeRoute, record.Name, j.Op.MachineID, j.Binding.ID, attachment, action, observation); err != nil {
			return err
		}
		if detach {
			return nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO volume_mount_paths(attachment_id,mount_path) VALUES(?,?)`, attachment, item.MountPath)
		return err
	})
}

func (j *Job) rejectSystemWithVolumes(ctx context.Context, failure error) error {
	if j.Intent.CreateVolumes == nil || j.Intent.CreateVolumes.Attached == 0 {
		j.Written = false
		return j.failBeforeDispatch(ctx, failure)
	}
	if control, ok := j.Runtime.(rt.VolumeControl); ok {
		return j.abortCreateVolumes(ctx, control, failure)
	}
	j.Written = true
	return j.fail(ctx, failure)
}

// Block inventory is emitted in the same order as virtio block enumeration in
// System guests. Cross-check the execution, attachment and read-only mode.
func (j *Job) mountSystemVolumes(ctx context.Context, ref rt.ExecutionRef, inventory rt.NativeInventory) (bool, error) {
	mounts, err := volumes.BindingMounts(ctx, j.DB.ReadDB(), j.Binding.ID)
	if err != nil || len(mounts) == 0 {
		return err == nil, err
	}
	guest, ok := j.Runtime.(rt.NativeGuestControl)
	if !ok {
		return false, j.fail(ctx, rt.ErrUnsupported)
	}
	retryable, err := mountVerifiedSystemVolumes(ctx, guest, ref, inventory, mounts)
	if err != nil {
		if retryable {
			return false, j.AwaitWorkerChange(ctx, rt.OperationChange{}, err)
		}
		return false, j.fail(ctx, err)
	}
	return true, nil
}

// MountVerifiedSystemVolumes verifies and mounts the specified data volumes inside a running System guest.
func MountVerifiedSystemVolumes(ctx context.Context, guest rt.NativeGuestControl, ref rt.ExecutionRef, inventory rt.NativeInventory, mounts []volumes.Mount) (bool, error) {
	return mountVerifiedSystemVolumes(ctx, guest, ref, inventory, mounts)
}

// InventoryHasDataAttachment reports whether the live VMM inventory currently
// holds the exact data volume attachment for the running execution epoch.
func InventoryHasDataAttachment(inventory rt.NativeInventory, ref rt.ExecutionRef, attachmentID string) bool {
	blocks := make([]*rt.NativeBlock, 0, len(inventory.Inventory.Devices))
	for _, device := range inventory.Inventory.Devices {
		if device.VirtioType == 2 && device.Block != nil {
			blocks = append(blocks, device.Block)
		}
	}
	index := slices.IndexFunc(blocks, func(block *rt.NativeBlock) bool {
		a := block.ManagedAttachment
		return a != nil && a.Role == "data" && a.AttachmentID == attachmentID && a.ExecutionEpoch == ref.ExecutionEpoch
	})
	return index >= 1 && index <= 25
}

// UnmountVerifiedSystemVolume cleanly unmounts a data volume inside a running System guest before live hot-detach.
func UnmountVerifiedSystemVolume(ctx context.Context, guest rt.NativeGuestControl, ref rt.ExecutionRef, inventory rt.NativeInventory, attachmentID string) (bool, error) {
	blocks := make([]*rt.NativeBlock, 0, len(inventory.Inventory.Devices))
	for _, device := range inventory.Inventory.Devices {
		if device.VirtioType == 2 && device.Block != nil {
			blocks = append(blocks, device.Block)
		}
	}
	index := slices.IndexFunc(blocks, func(block *rt.NativeBlock) bool {
		a := block.ManagedAttachment
		return a != nil && a.Role == "data" && a.AttachmentID == attachmentID && a.ExecutionEpoch == ref.ExecutionEpoch
	})
	if index < 1 || index > 25 {
		return false, &Failure{Code: "VOLUME_MOUNT_UNVERIFIED", Message: "attached data device was not found in live VM inventory"}
	}
	exec := rt.ExecRequest{
		Command: []string{"/bin/sh", "-ec", unmountSystemVolume, "unmount-volume",
			fmt.Sprintf("/dev/vd%c", 'a'+index)},
		TimeoutSeconds: 20,
	}
	result, err := guest.GuestExec(ctx, ref, exec)
	if err != nil {
		if workerclient.RetryDelivery(err) || errors.Is(err, rt.ErrNotFound) {
			return true, err
		}
		return false, err
	}
	if result.ExitCode != 0 {
		detail := strings.TrimSpace(string(result.Stderr))
		if detail == "" {
			detail = "volume is currently busy inside the guest"
		}
		return false, &Failure{Code: "VOLUME_MOUNT_BUSY", Message: fmt.Sprintf("could not unmount volume before detach: %s", detail)}
	}
	return false, nil
}

func mountVerifiedSystemVolumes(ctx context.Context, guest rt.NativeGuestControl, ref rt.ExecutionRef, inventory rt.NativeInventory, mounts []volumes.Mount) (bool, error) {
	if len(mounts) == 0 {
		return false, nil
	}
	blocks := make([]*rt.NativeBlock, 0, len(inventory.Inventory.Devices))
	for _, device := range inventory.Inventory.Devices {
		if device.VirtioType == 2 && device.Block != nil {
			blocks = append(blocks, device.Block)
		}
	}
	for _, mount := range mounts {
		index := slices.IndexFunc(blocks, func(block *rt.NativeBlock) bool {
			a := block.ManagedAttachment
			return a != nil && a.Role == "data" && a.AttachmentID == mount.AttachmentID && a.ExecutionEpoch == ref.ExecutionEpoch
		})
		if index < 1 || index > 25 {
			return false, &Failure{"VOLUME_MOUNT_UNVERIFIED", "the Worker inventory lacks the exact data device for the requested mount"}
		}
		mode := "rw"
		if blocks[index].ReadOnly {
			mode = "ro"
		}
		exec := rt.ExecRequest{Command: []string{"/bin/sh", "-ec", mountSystemVolume, "mount-volume",
			fmt.Sprintf("/dev/vd%c", 'a'+index), mount.Path, mode, fmt.Sprint(blocks[index].CapacityBytes)}, TimeoutSeconds: 20}
		result, err := guest.GuestExec(ctx, ref, exec)
		if err != nil {
			if workerclient.RetryDelivery(err) || errors.Is(err, rt.ErrNotFound) {
				return true, err
			}
			return false, err
		}
		if result.ExitCode != 0 {
			return false, &Failure{"VOLUME_MOUNT_FAILED", fmt.Sprintf("could not mount volume at %s: %s", mount.Path, strings.TrimSpace(string(result.Stderr)))}
		}
	}
	return false, nil
}

const mountSystemVolume = `
PATH=/usr/sbin:/usr/bin:/sbin:/bin
disk=$1 target=$2 mode=$3 bytes=$4
# Allow a brief window after a live virtio-blk config-change IRQ for the guest kernel to refresh capacity.
i=0
while [ "$i" -lt 50 ]; do
    if test -b "$disk" && test "$(blockdev --getsize64 "$disk" 2>/dev/null || echo 0)" = "$bytes"; then
        break
    fi
    sleep 0.1
    i=$((i + 1))
done
test -b "$disk" && test "$(blockdev --getsize64 "$disk")" = "$bytes" || { echo 'data disk identity differs' >&2; exit 1; }
expected_ro=0
test "$mode" != ro || expected_ro=1
test "$(blockdev --getro "$disk")" = "$expected_ro" || { echo 'data disk access differs' >&2; exit 1; }
test "$(realpath -m -- "$target")" = "$target" || { echo 'mount directory resolves through a symbolic link' >&2; exit 1; }
blockdev --flushbufs "$disk" 2>/dev/null || true
fs=$(blkid -p -s TYPE -o value -- "$disk" || :)
if test -z "$fs"; then
    parts=$(lsblk -lnpo NAME,TYPE -- "$disk" | awk '$2 == "part" { print $1 }')
    set -- $parts
    if test "$#" = 0 && test "$mode" = rw; then
        # Only initialize a verifiably blank (all-zero) disk; never wipe a non-zero or corrupted disk.
        if python3 - "$disk" "$bytes" <<'PY'
import sys
path, size = sys.argv[1], int(sys.argv[2])
chunk = 1 << 20
zero = b"\x00" * chunk
with open(path, "rb") as f:
    spans = [(0, min(size, 4 << 20))]
    if size > (4 << 20):
        tail_start = max(4 << 20, size - (4 << 20))
        if tail_start > (4 << 20):
            mid = (size // 2) & ~4095
            spans.append((mid, min(chunk, tail_start - mid)))
        spans.append((tail_start, size - tail_start))
    for off, length in spans:
        f.seek(off)
        rem = length
        while rem > 0:
            buf = f.read(min(chunk, rem))
            if not buf or buf != zero[:len(buf)]:
                sys.exit(1)
            rem -= len(buf)
PY
        then
            mkfs.ext4 -qF -m 0 -L pock_init_chown -E lazy_itable_init=1,lazy_journal_init=1 -- "$disk" >/dev/null
            fs=$(blkid -p -s TYPE -o value -- "$disk" || :)
        fi
    fi
    if test -z "$fs"; then
        test "$#" = 1 || { echo 'expected a filesystem on the data disk or one partition' >&2; exit 1; }
        disk=$1
        fs=$(blkid -p -s TYPE -o value -- "$disk")
    fi
fi
finish_init_chown() {
    if test "$mode" = rw && test "$(blkid -p -s LABEL -o value -- "$disk" || :)" = pock_init_chown; then
        if id -u pock >/dev/null 2>&1; then
            chown pock:pock "$target"
        fi
        e2label "$disk" ""
    fi
}
if source=$(findmnt -nr -o SOURCE --mountpoint "$target"); then
    test "$source" = "$disk" && findmnt -n --options "$mode" --mountpoint "$target" >/dev/null
    finish_init_chown
    exit
fi
mkdir -p -- "$target"
options=$mode
case "$mode:$fs" in
    ro:ext3|ro:ext4) options=ro,noload ;;
    ro:xfs) options=ro,norecovery ;;
    ro:btrfs) options=ro,nologreplay ;;
esac
mount -t "$fs" -o "$options" -- "$disk" "$target"
finish_init_chown
findmnt -n --source "$disk" --mountpoint "$target" --options "$mode" >/dev/null
`

const unmountSystemVolume = `
PATH=/usr/sbin:/usr/bin:/sbin:/bin
disk=$1
test -b "$disk" || exit 0
python3 - "$disk" <<'PY'
import os, re, subprocess, sys

disk = os.path.realpath(sys.argv[1])

def unescape(s):
    return re.sub(r"\\([0-7]{3})", lambda m: chr(int(m.group(1), 8)), s)

targets = []
with open("/proc/self/mountinfo", "r", encoding="utf-8", errors="surrogateescape") as f:
    for line in f:
        sep = line.find(" - ")
        if sep < 0:
            continue
        left = line[:sep].split()
        right = line[sep + 3:].split()
        if len(left) < 5 or len(right) < 2:
            continue
        mountpoint = unescape(left[4])
        source = unescape(right[1])
        if not source.startswith("/dev/"):
            continue
        real_src = os.path.realpath(source)
        if real_src == disk or (real_src.startswith(disk) and real_src[len(disk):len(disk) + 1].isdigit()):
            targets.append(mountpoint)

if targets:
    subprocess.run(["sync"], check=True)
    for mp in sorted(set(targets), key=len, reverse=True):
        res = subprocess.run(["umount", mp], capture_output=True, text=True)
        if res.returncode != 0:
            if res.stderr:
                sys.stderr.write(res.stderr)
            sys.exit(res.returncode)
PY
blockdev --flushbufs "$disk" 2>/dev/null || true
`
