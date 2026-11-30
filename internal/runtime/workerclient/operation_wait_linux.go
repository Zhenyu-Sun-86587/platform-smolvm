package workerclient

import (
	"context"
	"encoding/json"
	"errors"

	rt "sandbox-platform/internal/runtime"
)

func (c Client) WaitOperationChange(ctx context.Context, in rt.OperationChange) (bool, error) {
	var out struct {
		Changed bool `json:"changed"`
	}
	raw, _, err := c.call(ctx, request{Method: "WaitOperationChange", Payload: in}, nil, nil)
	if err != nil {
		var fault *Fault
		if errors.As(err, &fault) && fault.Code == "E_CAPABILITY_UNSUPPORTED" {
			return false, rt.ErrUnsupported
		}
		return false, err
	}
	err = json.Unmarshal(raw, &out)
	return out.Changed, err
}
