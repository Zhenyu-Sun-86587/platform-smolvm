package workerclient

import (
	"context"
	"errors"
	"slices"

	rt "sandbox-platform/internal/runtime"
)

type EgressPolicy struct {
	PolicyRevision int64    `json:"policy_revision"`
	Hosts          []string `json:"hosts"`
	CIDRs          []string `json:"cidrs"`
	DenyAll        bool     `json:"deny_all"`
}

type ApplyEgressRequest struct {
	Expected Execution    `json:"expected"`
	Policy   EgressPolicy `json:"policy"`
}

type EgressControl interface {
	GetEgressAllowlist(context.Context, Execution) (EgressPolicy, error)
	ApplyEgressAllowlist(context.Context, ApplyEgressRequest) (EgressPolicy, error)
}

func EgressForAdapter(adapter rt.Adapter, bundle string) EgressControl {
	return adapterAs[EgressControl](adapter, bundle)
}

func (c Client) GetEgressAllowlist(ctx context.Context, expected Execution) (EgressPolicy, error) {
	result, err := callJSON[EgressPolicy](c, ctx, request{Method: "GetEgressAllowlist", Expected: &expected})
	return result, EgressFault(err)
}

func (c Client) ApplyEgressAllowlist(ctx context.Context, change ApplyEgressRequest) (EgressPolicy, error) {
	result, err := callJSON[EgressPolicy](c, ctx, request{
		Method: "ApplyEgressAllowlist", Expected: &change.Expected, Payload: change.Policy,
	})
	if err != nil {
		var fault *Fault
		if errors.As(err, &fault) {
			return EgressPolicy{}, EgressFault(err)
		}
		return EgressPolicy{}, rt.ErrUncertain
	}
	if !result.Equal(change.Policy) {
		return EgressPolicy{}, rt.ErrUncertain
	}
	return result, nil
}

func (policy EgressPolicy) Equal(other EgressPolicy) bool {
	return policy.PolicyRevision == other.PolicyRevision && policy.DenyAll == other.DenyAll &&
		slices.Equal(policy.Hosts, other.Hosts) && slices.Equal(policy.CIDRs, other.CIDRs)
}

func EgressFault(err error) error {
	var fault *Fault
	if errors.As(err, &fault) && (fault.Code == "E_UNKNOWN_METHOD" || fault.Code == "E_CAPABILITY_UNSUPPORTED") {
		return rt.ErrUnsupported
	}
	return err
}
