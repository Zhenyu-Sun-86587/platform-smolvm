package deployops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

const workerSlice = "smolvmdeep.slice"

// A percentage-based systemd limit can still reflect the RAM available before
// ballooning. Only replace a finite limit that no longer reserves host memory.
func workerMemoryLimit(host fs.FS) (uint64, error) {
	group := "sys/fs/cgroup/" + workerSlice + "/"
	raw, err := fs.ReadFile(host, group+"memory.max")
	if err != nil {
		return 0, err
	}
	value := strings.TrimSpace(string(raw))
	if value == "max" {
		return 0, nil
	}
	currentLimit, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("read %s memory.max: %w", workerSlice, err)
	}
	raw, err = fs.ReadFile(host, "proc/meminfo")
	if err != nil {
		return 0, err
	}
	totalKiB, _ := hostMemoryKiB(string(raw))
	if totalKiB == 0 {
		return 0, errors.New("host MemTotal is unavailable")
	}
	total := totalKiB * 1024
	reserve := min(uint64(256<<20), total/4) // The Worker's startup requirement.
	if currentLimit <= total-reserve {
		return 0, nil
	}
	pageSize := uint64(os.Getpagesize())
	limit := (total * 3 / 4) / pageSize * pageSize // Match the cgroup's page rounding.
	raw, err = fs.ReadFile(host, group+"memory.current")
	if err != nil {
		return 0, err
	}
	usage, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("read %s memory.current: %w", workerSlice, err)
	}
	if usage >= limit {
		return 0, fmt.Errorf("cannot lower %s MemoryMax to %d MiB while it is using %d MiB",
			workerSlice, limit>>20, usage>>20)
	}
	return limit, nil
}

func (e *engine) refreshWorkerMemoryLimit() error {
	limit, err := workerMemoryLimit(os.DirFS("/"))
	if err != nil || limit == 0 {
		return err
	}
	e.phase(fmt.Sprintf("Adjusting the VM memory limit to %d MiB…", limit>>20),
		fmt.Sprintf("按当前主机内存将虚拟机内存上限调整为 %d MiB…", limit>>20))
	return e.system("set-property", "--runtime", workerSlice, "MemoryMax="+strconv.FormatUint(limit, 10))
}
