package platformapi

import (
	"context"
	"database/sql"

	"sandbox-platform/internal/registry"
)

// Only the attested relay constructs this request authority. The public API
// keeps using its ordinary management principal and credential.
type agentDelegation struct {
	credential    string
	check         func(context.Context) error
	admitMutation func(context.Context, *sql.Tx) error
	admitStart    func(context.Context, *sql.Tx, registry.Operation, bool) error
}

type agentDelegationKey struct{}

func agentDelegationFrom(ctx context.Context) *agentDelegation {
	d, _ := ctx.Value(agentDelegationKey{}).(*agentDelegation)
	return d
}
