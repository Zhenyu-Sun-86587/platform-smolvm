//go:build linux

package deployobserve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
	"sandbox-platform/internal/runtime/customsmolvm"
	"sandbox-platform/internal/runtime/workerclient"
)

func verifyRuntimeManifest(raw []byte, digest, reader string) error {
	return (customsmolvm.Route{Bundle: digest, Reader: reader}).VerifyManifest(raw)
}

func openRead(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
}

func observeLock(path string) Lock {
	result := Lock{Path: path}
	if path == "" {
		result.Evidence = Evidence{Unknown, "installation lock path is unspecified"}
		return result
	}
	info, err := os.Stat(path)
	if err != nil {
		result.Evidence = absent(err)
		return result
	}
	if !info.Mode().IsRegular() {
		result.Evidence = Evidence{Mismatch, "expected an installer lock file"}
		return result
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		result.Evidence = absent(err)
		return result
	}
	key := fmt.Sprintf("%02x:%02x:%d", unix.Major(st.Dev), unix.Minor(st.Dev), st.Ino)
	f, err := os.Open("/proc/locks")
	if err != nil {
		result.Evidence = Evidence{Unknown, "cannot inspect kernel lock table"}
		return result
	}
	defer f.Close()
	// The legacy installer uses flock(1) on the same file. Read the current
	// kernel locks without creating the file or competing for its lock.
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) > 5 && fields[1] == "FLOCK" && fields[5] == key {
			result.Held = true
		}
	}
	if scanner.Err() != nil {
		result.Evidence = Evidence{Unknown, "cannot inspect kernel lock table"}
	} else {
		result.Evidence = Evidence{State: Present}
	}
	return result
}

func observeUnit(ctx context.Context, dir, name string) Unit {
	path := observePath("unit", filepath.Join(dir, name), false)
	unit := Unit{Name: name, Evidence: path.Evidence, Digest: path.Digest, Activity: Unknown}
	output, err := runLocal(ctx, "systemctl", "show", "--no-pager", "--property=LoadState,ActiveState,FragmentPath,DropInPaths,NeedDaemonReload", "--", name)
	var load, activity, fragment, dropIns, reload string
	for _, line := range strings.Split(string(output), "\n") {
		switch key, value, _ := strings.Cut(line, "="); key {
		case "LoadState":
			load = value
		case "ActiveState":
			activity = value
		case "FragmentPath":
			fragment = value
		case "DropInPaths":
			dropIns = value
		case "NeedDaemonReload":
			reload = value
		}
	}
	if load == "not-found" && path.State == Missing {
		unit.Activity = "inactive"
	} else if err == nil && load == "loaded" {
		switch activity {
		case "active", "reloading":
			unit.Activity = "active"
		case "inactive", "failed":
			unit.Activity = "inactive"
		case "activating", "deactivating":
			unit.Activity = "transitioning"
		}
	}
	if load == "loaded" {
		managedInfo, managedErr := os.Stat(path.Path)
		fragmentInfo, fragmentErr := os.Stat(fragment)
		switch {
		// Older units referenced an implicit slice, which has no fragment.
		// Its absence on disk is a normal create action in the managed upgrade.
		case name == "smolvmdeep.slice" && unit.State == Missing && fragment == "" && dropIns == "":
		case unit.State == Missing || (managedErr == nil && fragmentErr == nil && !os.SameFile(managedInfo, fragmentInfo)):
			unit.Evidence = Evidence{Mismatch, "systemd loaded this unit from outside the managed unit path"}
		case dropIns != "":
			unit.Evidence = Evidence{Mismatch, "systemd loaded drop-ins outside the managed unit definition"}
		case reload == "yes":
			unit.Evidence = Evidence{Mismatch, "systemd has not loaded the managed unit on disk"}
		case unit.State == Present && (managedErr != nil || fragmentErr != nil):
			unit.Evidence = Evidence{Unknown, "cannot compare the loaded systemd fragment to the managed unit file"}
		}
	} else if unit.State == Present && unit.Activity == Unknown {
		unit.Detail = "cannot determine systemd unit activity"
	}
	return unit
}

func runLocal(ctx context.Context, name string, args ...string) ([]byte, error) {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	command := exec.CommandContext(probe, name, args...)
	return command.Output()
}

func capability(id string, state Evidence, value string) Capability {
	return Capability{ID: id, Evidence: state, Value: value}
}

func observeWorkerBroker(ctx context.Context, data, bundle string) string {
	client := workerclient.Client{Socket: filepath.Join(data, "worker.sock"), Bundle: bundle}
	health, err := client.Health(ctx)
	switch {
	case err == nil:
		return health.State
	case health.State == "recovering" && health.BrokerSessionID != "" && health.HostBootID != "":
		return health.State
	case errors.Is(err, fs.ErrNotExist):
		return Missing
	default:
		return Unknown
	}
}

func observeWorker(ctx context.Context, id string, worker *WorkerProfile, requiredKVM []string) []Capability {
	out := []Capability{
		checkKVM(requiredKVM),
		checkCPUFlags(worker.CPUFlags),
		checkText("clocksource", "/sys/devices/system/clocksource/clocksource0/current_clocksource", worker.Clocksource),
		checkText("kernel-release", "/proc/sys/kernel/osrelease", worker.KernelRelease),
		checkCgroup(),
		checkDisk(worker.Disk),
	}
	if worker.KernelABI != "" {
		out = append(out, checkKernelABI(worker.KernelABI))
	}
	for _, domain := range sorted(worker.OverlayDomains) {
		wg := checkWireGuard(ctx, id, domain, worker)
		for i := range wg {
			wg[i].Domain = domain
		}
		out = append(out, wg...)
	}
	return out
}

func checkKVM(required []string) Capability {
	info, err := os.Stat("/dev/kvm")
	switch {
	case err != nil:
		return capability("kvm", absent(err), "")
	case info.Mode()&(os.ModeDevice|os.ModeCharDevice) != os.ModeDevice|os.ModeCharDevice:
		return capability("kvm", Evidence{Mismatch, "/dev/kvm is not a character device"}, "")
	}
	device, err := os.OpenFile("/dev/kvm", os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		return capability("kvm", absent(err), "")
	}
	defer device.Close()
	const kvmGetAPIVersion = 0xae00
	version, _, errno := unix.Syscall(unix.SYS_IOCTL, device.Fd(), kvmGetAPIVersion, 0)
	if errno != 0 {
		return capability("kvm", Evidence{Unknown, "cannot query the KVM API"}, "")
	}
	if version != 12 {
		return capability("kvm", Evidence{Mismatch, "Worker requires KVM API version 12"}, strconv.FormatUint(uint64(version), 10))
	}
	caps := map[string]uintptr{
		"KVM_CAP_IRQCHIP": 0, "KVM_CAP_USER_MEMORY": 3, "KVM_CAP_SET_TSS_ADDR": 4,
		"KVM_CAP_IRQFD": 32, "KVM_CAP_IOEVENTFD": 36,
	}
	if len(required) == 0 {
		required = []string{"KVM_CAP_IOEVENTFD", "KVM_CAP_IRQCHIP", "KVM_CAP_IRQFD", "KVM_CAP_SET_TSS_ADDR", "KVM_CAP_USER_MEMORY"}
	}
	const kvmCheckExtension = 0xae03
	for _, name := range required {
		id, known := caps[name]
		if !known {
			return capability("kvm", Evidence{Unknown, "no read-only probe for required KVM capability " + name}, "12")
		}
		supported, _, errno := unix.Syscall(unix.SYS_IOCTL, device.Fd(), kvmCheckExtension, id)
		if errno != 0 {
			return capability("kvm", Evidence{Unknown, "cannot check required KVM capability " + name}, "12")
		}
		if supported == 0 {
			return capability("kvm", Evidence{Mismatch, "required KVM capability is unavailable: " + name}, "12")
		}
	}
	return capability("kvm", Evidence{State: Present}, "12")
}

func checkCPUFlags(required []string) Capability {
	state := Evidence{State: Present}
	raw, err := readMetadata("/proc/cpuinfo")
	if err != nil {
		return capability("cpu-flags", absent(err), "")
	}
	seen := false
	missing := make(map[string]bool)
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, _ := strings.Cut(line, ":")
		if strings.TrimSpace(key) != "flags" {
			continue
		}
		seen = true
		flags := strings.Fields(value)
		for _, flag := range required {
			if !slices.Contains(flags, flag) {
				missing[flag] = true
			}
		}
	}
	if !seen {
		state = Evidence{Unknown, "CPU flag information is unavailable"}
	} else if len(missing) != 0 {
		var flags []string
		for flag := range missing {
			flags = append(flags, flag)
		}
		state = Evidence{Mismatch, "missing CPU flags: " + strings.Join(sorted(flags), ", ")}
	}
	return capability("cpu-flags", state, "")
}

func checkText(id, path, expected string) Capability {
	raw, err := readMetadata(path)
	if err != nil {
		return capability(id, absent(err), "")
	}
	value := strings.TrimSpace(string(raw))
	if value == "" || len(value) > 256 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return capability(id, Evidence{Unknown, "kernel value is unavailable"}, "")
	}
	if expected != "" && value != expected {
		return capability(id, Evidence{Mismatch, "observed kernel value differs from the required value"}, value)
	}
	return capability(id, Evidence{State: Present}, value)
}

func checkKernelABI(expected string) Capability {
	raw, err := readMetadata("/sys/kernel/smolvm_cow/abi")
	if err != nil {
		return capability("kernel-abi", absent(err), "")
	}
	return parseKernelABI(raw, expected)
}

// SupportsKernelCowV1 reports whether the marker matches the frozen v1 layout.
func SupportsKernelCowV1(raw []byte) bool {
	return parseKernelABI(raw, "smolvm_cow_v1").State == Present
}

func parseKernelABI(raw []byte, expected string) Capability {
	const layoutV1 = "sha256:03e38c51fd9ac381993e22a9e9116060a0d867f39da57de3b717a2c6fa3a37a2"
	fields := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(fields) != 3 {
		return capability("kernel-abi", Evidence{Unknown, "unrecognized Worker ABI marker"}, "")
	}
	id, validID := strings.CutPrefix(fields[0], "abi_id=")
	syscall, hasSyscall := strings.CutPrefix(fields[1], "syscall_nr=")
	layout, hasLayout := strings.CutPrefix(fields[2], "layout_sha256=")
	nr, err := strconv.ParseUint(syscall, 10, 32)
	digest := "sha256:" + layout
	if !validID || !validReader(id) || !hasSyscall || err != nil || nr == 0 || !hasLayout || !validDigest(digest) {
		return capability("kernel-abi", Evidence{Unknown, "unrecognized Worker ABI marker"}, "")
	}
	if (expected != id && expected != digest) || (id == "smolvm_cow_v1" && digest != layoutV1) {
		return capability("kernel-abi", Evidence{Mismatch, "Worker ABI ID or layout differs from the required ABI"}, id)
	}
	return capability("kernel-abi", Evidence{State: Present}, id)
}

func checkCgroup() Capability {
	raw, err := readMetadata("/sys/fs/cgroup/cgroup.controllers")
	if err != nil {
		return capability("cgroup-v2", absent(err), "")
	}
	if !slices.Contains(strings.Fields(string(raw)), "memory") {
		return capability("cgroup-v2", Evidence{Mismatch, "the cgroup v2 memory controller is unavailable"}, "")
	}
	return capability("cgroup-v2", Evidence{State: Present}, "")
}

func checkDisk(disk *Disk) Capability {
	if disk == nil {
		return capability("disk", Evidence{Unknown, "Worker disk is unspecified"}, "")
	}
	info, err := os.Stat(disk.Path)
	if err != nil {
		return capability("disk", absent(err), "")
	}
	if info.Mode()&(os.ModeDevice|os.ModeCharDevice) != os.ModeDevice {
		return capability("disk", Evidence{Mismatch, "configured Worker disk is not a block device"}, "")
	}
	prefix, suffix, _ := strings.Cut(disk.Identity, ":")
	dir := map[string]string{"by-id": "by-id", "uuid": "by-uuid", "partuuid": "by-partuuid", "label": "by-label"}[strings.ToLower(prefix)]
	if dir == "" || suffix == "" || suffix == "." || suffix == ".." || filepath.Base(suffix) != suffix {
		return capability("disk", Evidence{Unknown, "disk identity must be a by-id, uuid, partuuid or label reference"}, "")
	}
	identity, err := os.Stat(filepath.Join("/dev/disk", dir, suffix))
	if err != nil {
		return capability("disk", absent(err), "")
	}
	if !os.SameFile(info, identity) {
		var configuredDevice, identityDevice unix.Stat_t
		switch {
		case unix.Stat(disk.Path, &configuredDevice) != nil || unix.Stat(filepath.Join("/dev/disk", dir, suffix), &identityDevice) != nil:
			return capability("disk", Evidence{Unknown, "cannot compare Worker block device identities"}, "")
		case configuredDevice.Rdev != identityDevice.Rdev:
			return capability("disk", Evidence{Mismatch, "configured Worker disk refers to a different block device"}, "")
		}
	}
	device, err := openRead(disk.Path)
	if err != nil {
		return capability("disk", absent(err), "")
	}
	defer device.Close()
	current, err := device.Stat()
	if err != nil || !os.SameFile(info, current) {
		return capability("disk", Evidence{Unknown, "Worker disk changed during observation"}, "")
	}
	// Linux reports block device capacity in 512-byte sectors in sysfs.
	var st unix.Stat_t
	if err := unix.Fstat(int(device.Fd()), &st); err != nil {
		return capability("disk", Evidence{Unknown, "cannot inspect Worker disk capacity"}, "")
	}
	sizePath := fmt.Sprintf("/sys/dev/block/%d:%d/size", unix.Major(st.Rdev), unix.Minor(st.Rdev))
	raw, err := readMetadata(sizePath)
	if err != nil {
		return capability("disk", absent(err), "")
	}
	sectors, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 55)
	if err != nil {
		return capability("disk", Evidence{Unknown, "cannot inspect Worker disk capacity"}, "")
	}
	size := sectors * 512
	value := strconv.FormatUint(size, 10)
	if size < disk.MinimumBytes {
		return capability("disk", Evidence{Mismatch, "configured Worker disk is below the required size"}, value)
	}
	return capability("disk", Evidence{State: Present}, value)
}

func checkWireGuard(ctx context.Context, id, domain string, worker *WorkerProfile) []Capability {
	tool := Evidence{State: Present}
	wg, err := exec.LookPath("wg")
	if err != nil {
		tool = Evidence{Missing, "wg is unavailable"}
	}
	kernel := Evidence{State: Present}
	if _, err := os.Stat("/sys/module/wireguard"); err != nil {
		kernel = absent(err)
		kernel.Detail = "kernel WireGuard is not confirmed as loaded or built in"
	}
	config := checkOverlayConfig(id, domain, worker)
	ns := Evidence{Unknown, "Worker overlay configuration did not authorize the selected namespace"}
	if config.State == Present {
		ns = checkNamespace(ctx, worker.NetworkNamespace, wg)
	}
	return []Capability{
		capability("wireguard-tool", tool, ""),
		capability("wireguard-kernel", kernel, ""),
		capability("wireguard-namespace", ns, ""),
		capability("wireguard-config", config, ""),
	}
}

func checkNamespace(ctx context.Context, path, wg string) Evidence {
	if path == "" {
		return Evidence{Unknown, "authorized Worker namespace path is unspecified"}
	}
	ns, err := openRead(path)
	if err != nil {
		return absent(err)
	}
	defer ns.Close()
	initial, err := os.Stat("/proc/1/ns/net")
	if err != nil {
		return Evidence{Unknown, "cannot identify the VM's initial network namespace"}
	}
	const nsGetNSType = 0xb703
	nsType, err := unix.IoctlRetInt(int(ns.Fd()), nsGetNSType)
	info, statErr := ns.Stat()
	if err != nil || statErr != nil || nsType != unix.CLONE_NEWNET || os.SameFile(info, initial) {
		return Evidence{Mismatch, "configured path must identify a network namespace separate from PID 1"}
	}
	if wg == "" {
		return Evidence{Unknown, "wg is unavailable for an authorized namespace read"}
	}
	current, err := os.Stat("/proc/thread-self/ns/net")
	if err != nil {
		return Evidence{Unknown, "cannot determine the observer's network namespace"}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	probe := exec.CommandContext(probeCtx, wg, "show", "interfaces")
	if !os.SameFile(info, current) {
		probe = exec.CommandContext(probeCtx, "nsenter", "--net=/proc/self/fd/3", "--", wg, "show", "interfaces")
		probe.ExtraFiles = []*os.File{ns}
	}
	if err := probe.Run(); err != nil {
		return Evidence{Unknown, "cannot perform a read-only WireGuard query in the configured namespace"}
	}
	return Evidence{State: Present}
}

func checkOverlayConfig(id, domain string, worker *WorkerProfile) Evidence {
	// Match M11's protected-text requirements before reading the selection.
	f, err := os.OpenFile(worker.OverlayConfig, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return Evidence{Mismatch, "Worker overlay configuration may not be a symbolic link"}
		}
		return absent(err)
	}
	defer f.Close()
	var st unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &st); err != nil {
		return Evidence{Unknown, "cannot inspect Worker overlay configuration ownership"}
	}
	const limit = 32 << 10
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != 0 || st.Mode&0o022 != 0 {
		return Evidence{Mismatch, "Worker overlay configuration requires a root-owned regular file with no group or world writes"}
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return absent(err)
	}
	if len(raw) > limit {
		return Evidence{Mismatch, "Worker overlay configuration exceeds its size limit"}
	}
	var config struct {
		Version   int    `json:"version"`
		WorkerID  string `json:"worker_id"`
		DomainID  string `json:"route_domain_id"`
		Namespace string `json:"worker_namespace"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return Evidence{Unknown, "cannot decode Worker overlay configuration"}
	}
	if config.Version != 1 || config.WorkerID != id || config.DomainID != domain || config.Namespace != worker.NetworkNamespace {
		return Evidence{Mismatch, "Worker overlay configuration differs from the selected Worker, domain or namespace"}
	}
	return Evidence{State: Present}
}

func linkCount(info fs.FileInfo) uint64 {
	st, _ := info.Sys().(*syscall.Stat_t)
	if st == nil {
		return 0
	}
	return uint64(st.Nlink)
}

func regularStamp(path string) (fs.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("path is not a regular file")
	}
	return info, nil
}
