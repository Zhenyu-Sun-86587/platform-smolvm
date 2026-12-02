package diagnostics

import (
	"testing"
	"testing/fstest"

	"sandbox-platform/internal/placement"
)

func TestHostBudgetFallback(t *testing.T) {
	proc := fstest.MapFS{
		"meminfo":         {Data: []byte("MemTotal: 102400 kB\nMemAvailable: 20480 kB\n")},
		"pressure/memory": {Data: []byte("some avg10=0.25\nfull avg10=0.00\n")},
		"pressure/cpu":    {Data: []byte("some avg10=2.14\n")},
	}
	budget, err := hostBudget(proc, 10<<30, 6<<30, 1<<30)
	if err != nil || budget.Validate() != nil || budget.Physical.MemoryMiB != 100 || *budget.Pressure.HeadroomBytes != 20<<20 ||
		budget.Pressure.Level != placement.PressureNormal || *budget.Pressure.CPUPSISomeAvg10 != 2.14 {
		t.Fatalf("unexpected host budget: %+v, %v", budget, err)
	}
	proc["pressure/io"] = &fstest.MapFile{Data: []byte("full avg10=3.50\n")}
	budget, err = hostBudget(proc, 10<<30, 6<<30, 1<<30)
	if err != nil || budget.Pressure.Level != placement.PressureHigh {
		t.Fatalf("IO PSI pressure: %+v, %v", budget, err)
	}
	budget, err = hostBudget(proc, 10<<30, 0, 1<<30)
	if err != nil || budget.Pressure.Level != placement.PressureCritical {
		t.Fatalf("exhausted filesystem: %+v, %v", budget, err)
	}
	proc["meminfo"] = &fstest.MapFile{Data: []byte("MemTotal: 102400 kB\n")}
	if _, err := hostBudget(proc, 10<<30, 6<<30, 1<<30); err == nil {
		t.Fatal("incomplete memory observation produced a budget")
	}
}
