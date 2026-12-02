package placement

import "math"

type CapacityRatios struct {
	CPU     float64 `json:"cpu_ratio"`
	Memory  float64 `json:"memory_ratio"`
	Storage float64 `json:"storage_ratio"`
}

type LocalCapacity struct {
	CapacityRatios
	Physical       Resources  `json:"physical"`
	Effective      Resources  `json:"effective"`
	BrokerCapacity *Resources `json:"broker_capacity,omitempty"`
}

func (p LocalCapacity) MaxRatios() CapacityRatios {
	maximum := CapacityRatios{16, 16, 16}
	if b := p.BrokerCapacity; b != nil {
		maximum = CapacityRatios{
			math.Min(16, float64(b.VCPUs)/float64(p.Physical.VCPUs)),
			math.Min(16, float64(b.MemoryMiB)/float64(p.Physical.MemoryMiB)),
			math.Min(16, float64(b.StorageBytes)/float64(p.Physical.StorageBytes)),
		}
	}
	return maximum
}

func (p *LocalCapacity) Scale() {
	scale := func(n int64, ratio float64) int64 {
		total := math.Round(float64(n) * ratio)
		if total >= float64(math.MaxInt64) {
			return math.MaxInt64
		}
		return int64(total)
	}
	p.Effective = Resources{VCPUs: scale(p.Physical.VCPUs, p.CPU), MemoryMiB: scale(p.Physical.MemoryMiB, p.Memory), StorageBytes: scale(p.Physical.StorageBytes, p.Storage)}
	if b := p.BrokerCapacity; b != nil {
		p.Effective.VCPUs = min(p.Effective.VCPUs, b.VCPUs)
		p.Effective.MemoryMiB = min(p.Effective.MemoryMiB, b.MemoryMiB)
		p.Effective.StorageBytes = min(p.Effective.StorageBytes, b.StorageBytes)
	}
}
