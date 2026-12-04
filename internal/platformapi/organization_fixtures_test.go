package platformapi

import (
	"testing"

	"sandbox-platform/internal/registry"
)

func fixtureOrganization(t *testing.T, db *registry.Store, principal string) string {
	t.Helper()
	org, err := db.CurrentOrganization(t.Context(), principal, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return org.ID
}

// Older focused tests directly seed their machine and binding rows. Give
// those fixtures explicit ownership before exercising a management route.
func fixtureOwnsMachines(t *testing.T, db *registry.Store, machines ...string) {
	t.Helper()
	for _, id := range machines {
		result, err := db.DB().ExecContext(t.Context(), `INSERT INTO machine_ownership(machine_id,organization_id,owner_principal_id,visibility)
			SELECT ?,m.organization_id,m.principal_id,'private' FROM installation_owner i
			JOIN organization_members m ON m.principal_id=i.principal_id AND m.role='owner'`, id)
		if err != nil {
			t.Fatal(err)
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			t.Fatalf("fixture ownership for %s: %d rows, %v", id, n, err)
		}
	}
}
