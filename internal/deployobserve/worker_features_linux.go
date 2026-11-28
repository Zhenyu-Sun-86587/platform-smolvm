//go:build linux

package deployobserve

import (
	"context"
	"debug/elf"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func observeWorkerFeatures(ctx context.Context, worker *WorkerProfile, bundle Bundle) []Capability {
	var out []Capability
	if worker.SavedFilesUnit != "" {
		out = append(out, observeSavedFiles(ctx, worker.SavedFilesUnit)...)
	}
	if bucket := worker.BucketStorage; bucket != nil {
		out = append(out,
			capability("bucket-broker-socket", checkBucketSocket(bucket.BrokerSocket), ""),
			capability("bucket-cache", checkBucketCache(bucket.CacheDir), ""),
			capability("bucket-block-range", checkBucketRange(bundle), ""),
		)
	}
	return out
}

func observeSavedFiles(ctx context.Context, unit string) []Capability {
	process, err := runLocal(ctx, "systemctl", "show", "--no-pager", "--property=MainPID", "--value", "--", unit)
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(process)))
	if err != nil || parseErr != nil || pid < 1 {
		state := Evidence{Unknown, "cannot identify the running managed Worker process"}
		return []Capability{
			capability("saved-files-mount-namespace", state, ""),
			capability("saved-files-loop", state, ""),
			capability("saved-files-tools", state, ""),
		}
	}
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	root := filepath.Join(proc, "root")
	return []Capability{
		capability("saved-files-mount-namespace", checkSavedMountNamespace(proc), ""),
		capability("saved-files-loop", checkSavedLoop(root), ""),
		capability("saved-files-tools", checkSavedFilesTools(root), ""),
	}
}

func checkSavedMountNamespace(proc string) Evidence {
	raw, err := readMetadata(filepath.Join(proc, "status"))
	if err != nil {
		return absent(err)
	}
	var caps, seccomp string
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, _ := strings.Cut(line, ":")
		switch key {
		case "CapEff":
			caps = strings.TrimSpace(value)
		case "Seccomp":
			seccomp = strings.TrimSpace(value)
		}
	}
	effective, err := strconv.ParseUint(caps, 16, 64)
	if err != nil || seccomp == "" {
		return Evidence{Unknown, "cannot determine effective Worker process restrictions"}
	}
	if effective&(1<<unix.CAP_SYS_ADMIN) == 0 {
		return Evidence{Mismatch, "Worker lacks CAP_SYS_ADMIN for the saved reader's private mount namespace"}
	}
	if _, err := os.Stat(filepath.Join(proc, "ns/mnt")); err != nil {
		return absent(err)
	}
	if seccomp != "0" {
		return Evidence{Unknown, "an active Worker seccomp filter prevents confirming namespace and mount access from process metadata"}
	}
	return Evidence{Present, "Worker mount namespace access and CAP_SYS_ADMIN prerequisites observed"}
}

func checkSavedLoop(root string) Evidence {
	var device unix.Stat_t
	if err := unix.Stat(filepath.Join(root, "dev/loop-control"), &device); err != nil {
		return absent(err)
	}
	if device.Mode&unix.S_IFMT != unix.S_IFCHR || unix.Major(device.Rdev) != 10 || unix.Minor(device.Rdev) != 237 {
		return Evidence{Mismatch, "Worker does not see the Linux loop-control device"}
	}
	return Evidence{State: Present}
}

func checkSavedFilesTools(root string) Evidence {
	for _, tool := range []string{"usr/sbin/e2fsck", "usr/sbin/losetup", "usr/bin/mount", "usr/bin/timeout"} {
		info, err := os.Stat(filepath.Join(root, tool))
		if err != nil {
			state := absent(err)
			state.Detail = "/" + tool + ": " + state.Detail
			return state
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return Evidence{Mismatch, "/" + tool + " is not an executable Worker tool"}
		}
	}
	return Evidence{State: Present}
}

func checkBucketSocket(path string) Evidence {
	var parent, socket unix.Stat_t
	if err := unix.Lstat(filepath.Dir(path), &parent); err != nil {
		return absent(err)
	}
	if err := unix.Lstat(path, &socket); err != nil {
		return absent(err)
	}
	if parent.Mode&unix.S_IFMT != unix.S_IFDIR || parent.Mode&0o077 != 0 ||
		socket.Mode&unix.S_IFMT != unix.S_IFSOCK || socket.Mode&0o777 != 0o600 || parent.Uid != socket.Uid {
		return Evidence{Mismatch, "Bucket broker requires an owner-only Unix socket and a private parent with the same owner"}
	}
	return Evidence{State: Present}
}

func checkBucketCache(path string) Evidence {
	info, err := os.Lstat(path)
	if err != nil {
		return absent(err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
		return Evidence{Mismatch, "Bucket cache must be a protected Worker-local directory"}
	}
	return Evidence{State: Present}
}

func checkBucketRange(bundle Bundle) Evidence {
	if bundle.State != Present {
		return Evidence{Unknown, "cannot establish the libkrun export without a verified RuntimeBundle"}
	}
	if bundle.blockRangeLibrary == "" {
		return Evidence{Missing, "the RuntimeBundle has no indexed libkrun library"}
	}
	file, _, err := openRegular(bundle.blockRangeLibrary)
	if err != nil {
		return absent(err)
	}
	defer file.Close()
	library, err := elf.NewFile(file)
	if err != nil {
		return Evidence{Mismatch, "the RuntimeBundle libkrun library is not a readable ELF"}
	}
	defer library.Close()
	symbols, err := library.DynamicSymbols()
	if err != nil {
		return Evidence{Unknown, "cannot inspect the RuntimeBundle libkrun dynamic exports"}
	}
	for _, symbol := range symbols {
		if symbol.Name == "krun_set_managed_block_range_v1" && symbol.Section != elf.SHN_UNDEF &&
			elf.ST_BIND(symbol.Info) == elf.STB_GLOBAL {
			return Evidence{State: Present}
		}
	}
	return Evidence{Missing, "libkrun does not export krun_set_managed_block_range_v1"}
}
