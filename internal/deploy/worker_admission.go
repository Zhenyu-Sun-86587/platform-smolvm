package deploy

import (
	"errors"
	"fmt"
	"math"
	"strconv"
)

// WorkerAdmission contains opt-in WorkerResource settings. Omission delegates
// to the installed Runtime's defaults and is preserved through plan and apply.
type WorkerAdmission struct {
	VCPUOversubRatio      *float64 `yaml:"vcpu_oversub_ratio,omitempty" json:"vcpu_oversub_ratio,omitempty"`
	MemoryOversubRatio    *float64 `yaml:"memory_oversub_ratio,omitempty" json:"memory_oversub_ratio,omitempty"`
	StorageOversubRatio   *float64 `yaml:"storage_oversub_ratio,omitempty" json:"storage_oversub_ratio,omitempty"`
	StorageMinFreeBytes   *uint64  `yaml:"storage_min_free_bytes,omitempty" json:"storage_min_free_bytes,omitempty"`
	StorageMinFreePercent *uint64  `yaml:"storage_min_free_percent,omitempty" json:"storage_min_free_percent,omitempty"`
	StartupRAMPerVMMiB    *uint64  `yaml:"startup_ram_per_vm_mib,omitempty" json:"startup_ram_per_vm_mib,omitempty"`
	ControlReserveMiB     *uint64  `yaml:"control_reserve_mib,omitempty" json:"control_reserve_mib,omitempty"`
	TieredPressure        *bool    `yaml:"tiered_pressure,omitempty" json:"tiered_pressure,omitempty"`
	PressureSoftMiB       *uint64  `yaml:"pressure_soft_headroom_mib,omitempty" json:"pressure_soft_headroom_mib,omitempty"`
	PressureHighMiB       *uint64  `yaml:"pressure_high_headroom_mib,omitempty" json:"pressure_high_headroom_mib,omitempty"`
	PressureCriticalMiB   *uint64  `yaml:"pressure_critical_headroom_mib,omitempty" json:"pressure_critical_headroom_mib,omitempty"`
	PressureWaitMS        *uint64  `yaml:"pressure_wait_ms,omitempty" json:"pressure_wait_ms,omitempty"`
}

func (a WorkerAdmission) ratios() map[string]*float64 {
	return map[string]*float64{
		"VCPU_OVERSUB_RATIO": a.VCPUOversubRatio, "MEMORY_OVERSUB_RATIO": a.MemoryOversubRatio, "STORAGE_OVERSUB_RATIO": a.StorageOversubRatio,
	}
}

func (a WorkerAdmission) validate() error {
	for name, ratio := range a.ratios() {
		if ratio != nil && (*ratio < 1 || math.IsInf(*ratio, 0) || math.IsNaN(*ratio)) {
			return fmt.Errorf("Worker admission %s requires a finite ratio of at least 1", name)
		}
	}
	if a.StorageMinFreePercent != nil && *a.StorageMinFreePercent > 100 {
		return errors.New("Worker admission storage_min_free_percent must be in [0, 100]")
	}
	if a.PressureWaitMS != nil && *a.PressureWaitMS > 15000 {
		return errors.New("Worker admission pressure_wait_ms must be in [0, 15000]")
	}
	thresholds := []*uint64{a.PressureCriticalMiB, a.PressureHighMiB, a.PressureSoftMiB}
	var prior *uint64
	for _, threshold := range thresholds {
		if threshold != nil {
			if prior != nil && *threshold <= *prior {
				return errors.New("Worker admission pressure headroom must increase from critical to high to soft")
			}
			prior = threshold
		}
	}
	return nil
}

func (a WorkerAdmission) Environment() map[string]string {
	env := make(map[string]string)
	for key, ratio := range a.ratios() {
		if ratio != nil {
			env["SMOLVM_WORKER_"+key] = strconv.FormatFloat(*ratio, 'f', -1, 64)
		}
	}
	for key, value := range map[string]*uint64{
		"STORAGE_MIN_FREE_BYTES":         a.StorageMinFreeBytes,
		"STORAGE_MIN_FREE_PERCENT":       a.StorageMinFreePercent,
		"STARTUP_RAM_PER_VM_MIB":         a.StartupRAMPerVMMiB,
		"CONTROL_RESERVE_MIB":            a.ControlReserveMiB,
		"PRESSURE_SOFT_HEADROOM_MIB":     a.PressureSoftMiB,
		"PRESSURE_HIGH_HEADROOM_MIB":     a.PressureHighMiB,
		"PRESSURE_CRITICAL_HEADROOM_MIB": a.PressureCriticalMiB,
		"PRESSURE_WAIT_MS":               a.PressureWaitMS,
	} {
		if value != nil {
			env["SMOLVM_WORKER_"+key] = strconv.FormatUint(*value, 10)
		}
	}
	if a.TieredPressure != nil {
		value := "0"
		if *a.TieredPressure {
			value = "1"
		}
		env["SMOLVM_WORKER_TIERED_PRESSURE"] = value
	}
	return env
}
