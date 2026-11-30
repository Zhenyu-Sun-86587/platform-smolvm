package placement

import (
	"math"
	"testing"
	"time"
)

func TestSampleValidatesModernAndHistoricalWorkerObservations(t *testing.T) {
	now := time.Now()
	q := Query{Nonce: "one", StartedAt: now.Add(-time.Second), CompletedAt: now}
	s := Sample{
		WorkerID: "worker", ControlEpoch: "epoch", Session: Session{"boot", "broker", "node"},
		Sequence: 1, QueryNonce: q.Nonce, Source: SourceWorkerBudget,
		Budget: Budget{Capacity: Resources{VCPUs: 4, MemoryMiB: 1024}},
	}
	if err := s.Validate(q, now); err != nil {
		t.Fatalf("historical Worker: %v", err)
	}
	mem, free, floor := int64(0), int64(0), int64(100)
	s.Budget.Physical = &Resources{VCPUs: 2, MemoryMiB: 512, StorageBytes: 1024}
	s.Budget.StorageAvailableBytes, s.Budget.StorageMinFreeBytes = &free, &floor
	s.Budget.Pressure = &WorkerPressure{Level: PressureCritical, HeadroomBytes: &mem}
	if err := s.Validate(q, now); err != nil {
		t.Fatalf("measured zero physical headroom with optional PSI unavailable: %v", err)
	}
	bad := math.NaN()
	s.Budget.Pressure.MemoryPSISomeAvg10 = &bad
	if err := s.Validate(q, now); err == nil {
		t.Fatal("non-finite PSI sample validated")
	}
}
