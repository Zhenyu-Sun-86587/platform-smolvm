package composio

import (
	"context"
	"strings"

	"sandbox-platform/internal/registry"
)

type accessScope struct {
	organization string
	shared       bool
}

type accessScopeKey struct{}

func WithOrganization(ctx context.Context, org string, shared bool) context.Context {
	return context.WithValue(ctx, accessScopeKey{}, accessScope{org, shared})
}

func currentScope(ctx context.Context) accessScope {
	scope, _ := ctx.Value(accessScopeKey{}).(accessScope)
	return scope
}

func connectionScope(ctx context.Context, principal string) []any {
	scope := currentScope(ctx)
	return []any{scope.organization, scope.shared, scope.shared, principal}
}

const eligibleConnection = "coalesce(organization_id,'')=? AND shared=? AND (?=1 OR principal_id=?)"

func selectorScope(ctx context.Context, selector string) (context.Context, string, error) {
	name, shared := strings.CutPrefix(selector, "shared:")
	if !shared {
		return ctx, selector, nil
	}
	scope := currentScope(ctx)
	if scope.organization == "" || !connectionAlias.MatchString(name) {
		return ctx, "", registry.ErrNotFound
	}
	return WithOrganization(ctx, scope.organization, true), name, nil
}

func SharedOrganizationScope(ctx context.Context) bool {
	return currentScope(ctx).shared
}
