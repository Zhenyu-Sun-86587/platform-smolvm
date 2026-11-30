package workerclient

import (
	"strings"
	"testing"

	"sandbox-platform/internal/placement"
)

func TestWorkerBudgetCompatibilityAndPhysicalEvidence(t *testing.T) {
	const base = `{"capacity":{"vcpus":16,"memory_mib":16384,"storage_bytes":42949672960},"allocated":{"vcpus":8,"memory_mib":2048,"storage_bytes":2147483648}`
	const physical = `,"physical":{"vcpus":8,"memory_mib":8192,"storage_bytes":8589934592},"storage_available_bytes":0,"storage_min_free_bytes":536870912,"memory_oversubscribed":true,"pressure":{"level":"high","headroom_bytes":0,"memory_psi_some_avg10":23.1}`
	old, err := decodeBudget([]byte(base + `}`))
	if err != nil || old.Pressure != nil || old.Physical != nil || old.Capacity.VCPUs != 16 {
		t.Fatalf("legacy budget: %+v, %v", old, err)
	}
	got, err := decodeBudget([]byte(base + physical + `}`))
	if err != nil || got.Physical.VCPUs != 8 || *got.StorageAvailableBytes != 0 ||
		got.MemoryOversubscribed == nil || !*got.MemoryOversubscribed ||
		got.Pressure.Level != placement.PressureHigh || *got.Pressure.HeadroomBytes != 0 ||
		got.Pressure.MemoryPSIFullAvg10 != nil || *got.Pressure.MemoryPSISomeAvg10 != 23.1 {
		t.Fatalf("physical budget: %+v, %v", got, err)
	}
	for _, replaced := range [][2]string{
		{`"headroom_bytes":0,`, ""},
		{`"storage_available_bytes":0,`, ""},
		{`"memory_mib":8192,`, ""},
		{`"storage_available_bytes":0`, `"storage_available_bytes":8589934593`},
		{`"level":"high"`, `"level":"unsupported"`},
		{`23.1`, `100.1`},
	} {
		raw := base + strings.Replace(physical, replaced[0], replaced[1], 1) + `}`
		if _, err := decodeBudget([]byte(raw)); err == nil {
			t.Fatalf("accepted an invalid updated budget: %s", raw)
		}
	}
}
