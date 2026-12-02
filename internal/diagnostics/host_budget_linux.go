package diagnostics

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"sandbox-platform/internal/placement"
)

// HostBudget samples physical resources on the local platform's storage filesystem.
// It supplies host observations for runtimes without a physical Worker budget.
func HostBudget(storageDir string, minFreeBytes uint64, minFreePercent int) (placement.Budget, error) {
	var disk unix.Statfs_t
	if err := unix.Statfs(storageDir, &disk); err != nil {
		return placement.Budget{}, err
	}
	if disk.Bsize <= 0 || disk.Blocks == 0 || disk.Blocks > math.MaxInt64/uint64(disk.Bsize) || disk.Bavail > disk.Blocks {
		return placement.Budget{}, errors.New("invalid host filesystem capacity")
	}
	total := int64(disk.Blocks) * disk.Bsize
	free := int64(disk.Bavail) * disk.Bsize
	// Heavy operations use both the controller's byte and percentage reserves.
	reserve := max(int64(min(minFreeBytes, math.MaxInt64)), total/100*int64(minFreePercent)+(total%100*int64(minFreePercent)+99)/100)
	return hostBudget(os.DirFS("/proc"), total, free, reserve)
}

func hostBudget(proc fs.FS, diskBytes, diskFree, diskReserve int64) (placement.Budget, error) {
	raw, err := fs.ReadFile(proc, "meminfo")
	if err != nil {
		return placement.Budget{}, err
	}
	var total, available int64 = -1, -1
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] != "kB" || fields[0] != "MemTotal:" && fields[0] != "MemAvailable:" {
			continue
		}
		kib, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || kib < 0 || kib > math.MaxInt64/1024 {
			return placement.Budget{}, errors.New("invalid host memory counter")
		}
		if fields[0] == "MemTotal:" {
			total = kib * 1024
		} else {
			available = kib * 1024
		}
	}
	if total < 1<<20 || available < 0 || available > total {
		return placement.Budget{}, errors.New("incomplete host memory observation")
	}
	memorySome, memoryFull := psiAvg10(proc, "memory")
	cpuSome, _ := psiAvg10(proc, "cpu")
	_, ioFull := psiAvg10(proc, "io")
	pressure := &placement.WorkerPressure{Level: placement.PressureNormal, HeadroomBytes: &available,
		MemoryPSISomeAvg10: memorySome, MemoryPSIFullAvg10: memoryFull, CPUPSISomeAvg10: cpuSome}
	// The fallback classifies host headroom and sustained stalls. Prefer the
	// broker's own policy and VM-slice limits whenever it reports them.
	switch {
	case diskFree == 0 || diskFree < diskReserve || available <= total/100 || (memoryFull != nil && *memoryFull >= 10) || (ioFull != nil && *ioFull >= 10):
		pressure.Level = placement.PressureCritical
	case available <= total/20 || (memoryFull != nil && *memoryFull >= 1) || (ioFull != nil && *ioFull >= 1):
		pressure.Level = placement.PressureHigh
	case available <= total/10 || (memorySome != nil && *memorySome >= 1) || (cpuSome != nil && *cpuSome >= 10):
		pressure.Level = placement.PressureSoft
	}
	physical := placement.Resources{VCPUs: int64(runtime.NumCPU()), MemoryMiB: total >> 20, StorageBytes: diskBytes}
	return placement.Budget{Physical: &physical, Capacity: physical, StorageAvailableBytes: &diskFree,
		StorageMinFreeBytes: &diskReserve, Pressure: pressure}, nil
}

func psiAvg10(proc fs.FS, resource string) (some, full *float64) {
	raw, err := fs.ReadFile(proc, "pressure/"+resource)
	if err != nil {
		return nil, nil
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		for _, field := range fields[1:] {
			avg, found := strings.CutPrefix(field, "avg10=")
			if !found {
				continue
			}
			value, err := strconv.ParseFloat(avg, 64)
			if err == nil && !math.IsNaN(value) && value >= 0 && value <= 100 {
				switch fields[0] {
				case "some":
					some = &value
				case "full":
					full = &value
				}
			}
		}
	}
	return some, full
}
