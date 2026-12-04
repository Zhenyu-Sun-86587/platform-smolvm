package agentauth

import (
	"context"
	"encoding/json"
	"time"

	rt "sandbox-platform/internal/runtime"
)

type GuestDelivery struct {
	Provider      string         `json:"provider"`
	Clean         bool           `json:"clean"`
	ClearPersonal bool           `json:"clear_personal,omitempty"`
	Credential    map[string]any `json:"credential,omitempty"`
	Setup         bool           `json:"setup,omitempty"`
	Email         string         `json:"email,omitempty"`
	AccountID     string         `json:"account_id,omitempty"`
}

func (d GuestDelivery) Apply(ctx context.Context, guest rt.NativeGuestControl, ref rt.ExecutionRef) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	defer clear(raw)
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	result, err := guest.GuestExec(ctx, ref, rt.ExecRequest{
		Command: []string{"/usr/sbin/runuser", "-u", "sandbox", "--", "/usr/bin/python3", "-I", "-c", GuestScript, "/home/sandbox"},
		Stdin:   string(raw), TimeoutSeconds: 10,
	})
	if err != nil || result.ExitCode != 0 {
		return rt.ErrUnavailable
	}
	return nil
}
