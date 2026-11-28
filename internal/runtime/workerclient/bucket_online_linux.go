package workerclient

import (
	"context"
	"encoding/json"
	"errors"

	rt "sandbox-platform/internal/runtime"
)

func BucketExecution(ref rt.ExecutionRef) Execution {
	return Execution{InstanceID: ref.InstanceID, IncarnationID: ref.IncarnationID, Epoch: ref.ExecutionEpoch}
}

func (c Client) BucketStatus(ctx context.Context, expected rt.ExecutionRef) (rt.BucketStorageStatus, error) {
	return c.bucket(ctx, "BucketStatus", expected, nil)
}

func (c Client) BucketConfigure(ctx context.Context, in rt.BucketStorageRequest) (rt.BucketStorageStatus, error) {
	payload := struct {
		Backend string `json:"backend,omitempty"`
		Attempt string `json:"attempt_id"`
		Sync    bool   `json:"sync,omitempty"`
	}{in.Backend, in.AttemptID, in.Sync}
	if in.InstanceID != in.Expected.InstanceID {
		return rt.BucketStorageStatus{}, rt.ErrInvalid
	}
	return c.bucket(ctx, "BucketConfigure", in.Expected, payload)
}

func (c Client) bucket(ctx context.Context, method string, ref rt.ExecutionRef, payload any) (rt.BucketStorageStatus, error) {
	expected := BucketExecution(ref)
	raw, _, err := c.call(ctx, request{Method: method, Expected: &expected, Payload: payload}, nil, nil)
	var out rt.BucketStorageStatus
	if err != nil {
		return out, BucketFault(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, rt.ErrUnavailable
	}
	return out, nil
}

// BucketFault maps Worker capability and fencing replies at both local and
// Node-routed entry points.
func BucketFault(err error) error {
	var fault *Fault
	if !errors.As(err, &fault) {
		return err
	}
	switch fault.Code {
	case "E_CAPABILITY_UNSUPPORTED":
		return rt.ErrUnsupported
	case "E_STALE_EXECUTION", "E_IDEMPOTENCY_CONFLICT", "E_STATE_CONFLICT":
		return rt.ErrConflict
	case "E_OPERATION_ACTIVE", "E_BUCKET_STORAGE_UNAVAILABLE":
		return rt.ErrUnavailable
	default:
		return err
	}
}
