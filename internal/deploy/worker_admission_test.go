package deploy

import (
	"math"
	"testing"
)

func TestWorkerAdmissionEmitsOnlyExplicitRuntimeSettings(t *testing.T) {
	ratio, zero, disabled := 2.5, uint64(0), false
	a := WorkerAdmission{MemoryOversubRatio: &ratio, StorageMinFreeBytes: &zero, TieredPressure: &disabled}
	if err := a.validate(); err != nil {
		t.Fatal(err)
	}
	env := a.Environment()
	if len(env) != 3 || env["SMOLVM_WORKER_MEMORY_OVERSUB_RATIO"] != "2.5" ||
		env["SMOLVM_WORKER_STORAGE_MIN_FREE_BYTES"] != "0" || env["SMOLVM_WORKER_TIERED_PRESSURE"] != "0" {
		t.Fatalf("explicit settings changed or defaults were applied by deploy: %+v", env)
	}
	invalidRatio := math.Inf(1)
	critical, high := uint64(400), uint64(380)
	invalidFloor, invalidWait := uint64(101), uint64(15001)
	for _, invalid := range []WorkerAdmission{
		{VCPUOversubRatio: &invalidRatio},
		{StorageMinFreePercent: &invalidFloor},
		{PressureWaitMS: &invalidWait},
		{PressureCriticalMiB: &critical, PressureHighMiB: &high},
	} {
		if err := invalid.validate(); err == nil {
			t.Fatalf("invalid Worker admission configuration accepted: %+v", invalid)
		}
	}
}
