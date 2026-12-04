package registry

import (
	"slices"
	"testing"

	"sandbox-platform/internal/networklabels"
)

func TestOrganizationNetworkLabels(t *testing.T) {
	policy := MachineNetworkPolicy{organizationID: "primary", PolicyRevision: 2, Networks: []string{"build", "office"}}
	a := policy.RuntimePolicy()
	if _, err := networklabels.Canonical(a.Networks); err != nil || len(a.Networks) != 2 {
		t.Fatalf("invalid Worker labels: %v %v", a.Networks, err)
	}
	policy.Networks = []string{"office"}
	office := policy.RuntimePolicy()
	if !slices.Contains(a.Networks, office.Networks[0]) {
		t.Fatal("same named networks should overlap within the organization")
	}
	policy.organizationID = "secondary"
	if slices.Contains(a.Networks, policy.RuntimePolicy().Networks[0]) {
		t.Fatal("identical network names overlapped across organizations")
	}
	policy.Networks = nil
	if defaultNetwork := policy.RuntimePolicy().Networks; len(defaultNetwork) != 1 || slices.Contains(office.Networks, defaultNetwork[0]) {
		t.Fatal("default membership overlapped with a named network", defaultNetwork)
	}
	policy.Isolated = true
	if got := policy.RuntimePolicy(); !got.Isolated || len(got.Networks) != 0 {
		t.Fatal("isolated machines should remain isolated without explicit membership", got)
	}
}
