package workerclient

import (
	"context"
	"errors"
)

type MemoryOptionsStatus struct {
	Hugepage2MB           *bool  `json:"hugepage_2mb_enabled"`
	TrustedKSM            *bool  `json:"trusted_ksm_enabled"`
	THPAvailable          bool   `json:"thp_available"`
	KernelCowPMDSupported bool   `json:"kernel_cow_pmd_supported"`
	KSMAvailable          bool   `json:"ksm_available"`
	KSMActive             bool   `json:"ksm_active"`
	PagesSharing          uint64 `json:"pages_sharing"`
	KSMStatus             string `json:"ksm_status"`
}

func (c Client) memoryOptions(ctx context.Context, method string, payload any) (MemoryOptionsStatus, error) {
	status, err := callJSON[MemoryOptionsStatus](c, ctx, request{Method: method, Payload: payload})
	if err == nil && (status.Hugepage2MB == nil || status.TrustedKSM == nil) {
		err = errors.New("missing Worker memory options")
	}
	return status, err
}

func (c Client) GetMemoryOptions(ctx context.Context) (MemoryOptionsStatus, error) {
	return c.memoryOptions(ctx, "GetMemoryOptions", struct{}{})
}

// MemoryOptionsPatch leaves omitted options under their existing deployment or catalog policy.
type MemoryOptionsPatch struct {
	Hugepage2MB *bool `json:"hugepage_2mb,omitempty"`
	TrustedKSM  *bool `json:"trusted_ksm,omitempty"`
}

func (c Client) SetMemoryOptions(ctx context.Context, patch MemoryOptionsPatch) (MemoryOptionsStatus, error) {
	return c.memoryOptions(ctx, "SetMemoryOptions", patch)
}
