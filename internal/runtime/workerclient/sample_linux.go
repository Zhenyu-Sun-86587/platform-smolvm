package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"sandbox-platform/internal/placement"
	rt "sandbox-platform/internal/runtime"
)

type Health struct {
	State                      string `json:"state"`
	HostBootID                 string `json:"host_boot_id"`
	BrokerSessionID            string `json:"broker_session_id"`
	MigrationTemplateRootReuse bool   `json:"migration_template_root_reuse,omitempty"`
	MigrationClosureStream     bool   `json:"migration_closure_stream,omitempty"`
	MigrationRamPrecopy        bool   `json:"migration_ram_precopy,omitempty"`
}

func (c Client) Health(ctx context.Context) (Health, error) {
	var h Health
	raw, _, err := c.call(ctx, request{Method: "Health"}, nil, nil)
	if err != nil {
		return h, err
	}
	if err = json.Unmarshal(raw, &h); err != nil {
		return h, err
	}
	if h.State != "ready" || h.HostBootID == "" || h.BrokerSessionID == "" {
		return h, errors.New("Worker catalog has not established a ready session")
	}
	return h, nil
}

// RecoverCatalog asks the Worker to finish recovery for its current broker session.
// The Worker keeps its fence closed while any operations or resources are unresolved.
func (c Client) RecoverCatalog(ctx context.Context) error {
	health, err := c.Health(ctx)
	if err == nil || health.State != "recovering" || health.BrokerSessionID == "" || health.HostBootID == "" {
		return err
	}
	_, _, err = c.call(ctx, request{
		Method:  "CompleteRecovery",
		Payload: map[string]string{"broker_session_id": health.BrokerSessionID},
	}, nil, nil)
	return err
}

func (c Client) Budget(ctx context.Context) (placement.Budget, error) {
	raw, _, err := c.call(ctx, request{Method: "QueryWorkerBudget"}, nil, nil)
	if err != nil {
		return placement.Budget{}, err
	}
	return decodeBudget(raw)
}

func decodeBudget(raw json.RawMessage) (placement.Budget, error) {
	type vector struct {
		VCPU    *int64 `json:"vcpus"`
		Memory  *int64 `json:"memory_mib"`
		Storage *int64 `json:"storage_bytes"`
	}
	var fields struct {
		Capacity              vector                    `json:"capacity"`
		Allocated             vector                    `json:"allocated"`
		Physical              *vector                   `json:"physical"`
		StorageAvailableBytes *int64                    `json:"storage_available_bytes"`
		StorageMinFreeBytes   *int64                    `json:"storage_min_free_bytes"`
		Pressure              *placement.WorkerPressure `json:"pressure"`
		MemoryOversubscribed  *bool                     `json:"memory_oversubscribed"`
	}
	var b placement.Budget
	if err := json.Unmarshal(raw, &fields); err != nil {
		return b, err
	}
	vectors := []struct {
		v   vector
		dst *placement.Resources
	}{{fields.Capacity, &b.Capacity}, {fields.Allocated, &b.Allocated}}
	if fields.Physical != nil {
		b.Physical = &placement.Resources{}
		vectors = append(vectors, struct {
			v   vector
			dst *placement.Resources
		}{*fields.Physical, b.Physical})
	}
	for _, p := range vectors {
		if p.v.VCPU == nil || p.v.Memory == nil || p.v.Storage == nil {
			return b, errors.New("Worker budget is incomplete")
		}
		p.dst.VCPUs, p.dst.MemoryMiB, p.dst.StorageBytes = *p.v.VCPU, *p.v.Memory, *p.v.Storage
	}
	b.StorageAvailableBytes, b.StorageMinFreeBytes, b.Pressure = fields.StorageAvailableBytes, fields.StorageMinFreeBytes, fields.Pressure
	b.MemoryOversubscribed = fields.MemoryOversubscribed
	return b, b.Validate()
}

type immutableBlock struct {
	ID      string  `json:"resource_id"`
	Digest  string  `json:"content_sha256"`
	Bytes   int64   `json:"capacity_bytes"`
	Backing *string `json:"backing_id"`
	Volume  *string `json:"volume_id"`
	Format  string  `json:"format"`
}

func (c Client) immutableBlock(ctx context.Context, generation string) (immutableBlock, error) {
	raw, _, err := c.call(ctx, request{Method: "QueryResource", Payload: map[string]string{"resource_id": generation}}, nil, nil)
	if err != nil {
		return immutableBlock{}, err
	}
	var r struct {
		ID         string `json:"resource_id"`
		Kind       string `json:"kind"`
		State      string `json:"state"`
		Durability string `json:"durability"`
		Immutable  bool   `json:"immutable"`
		CreatedBy  string `json:"created_by_operation"`
		Descriptor struct {
			Schema string         `json:"schema"`
			Object immutableBlock `json:"object"`
		} `json:"descriptor"`
	}
	if err = json.Unmarshal(raw, &r); err != nil {
		return immutableBlock{}, err
	}
	o := r.Descriptor.Object
	if r.ID != generation || o.ID != generation || r.Kind != "descriptor" || r.State != "available" ||
		!r.Immutable || r.Durability != "durable" || r.CreatedBy == "" ||
		r.Descriptor.Schema != "ManagedBlockObject/1" || o.Bytes <= 0 || o.Bytes%512 != 0 {
		return immutableBlock{}, fmt.Errorf("%w: Worker did not confirm an immutable block generation", rt.ErrConflict)
	}
	receipt, err := c.QueryOperation(ctx, r.CreatedBy)
	if err != nil {
		return immutableBlock{}, err
	}
	if receipt.Phase != "COMPLETED" {
		return immutableBlock{}, fmt.Errorf("%w: block generation creation has no completed receipt", rt.ErrConflict)
	}
	return o, nil
}

// VerifyRoot confirms the immutable raw root and its content digest in the
// installed Bundle. It returns only the size.
func (c Client) VerifyRoot(ctx context.Context, generation, digest string) (int64, error) {
	o, err := c.immutableBlock(ctx, generation)
	if err != nil {
		return 0, err
	}
	if o.Digest != digest || o.Backing != nil || o.Volume != nil || o.Format != "raw" {
		return 0, errors.New("Worker generation differs from the immutable template root")
	}
	return o.Bytes, nil
}

// VerifyBackupGeneration confirms the selected immutable generation is on
// this Worker and was created under this Bundle. Block generations may be
// shared by routes using the same Worker and Bundle. The Worker pins and
// validates their entire ancestry when preparing the closure.
func (c Client) VerifyBackupGeneration(ctx context.Context, generation string) error {
	_, err := c.immutableBlock(ctx, generation)
	return err
}
