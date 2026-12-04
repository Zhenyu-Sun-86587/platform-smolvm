package platformapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"sandbox-platform/internal/gitcredentials"
)

func TestSharedGitHubAppEnablesManagedGitIdentity(t *testing.T) {
	s, machine, insert := testIngressServer(t)
	ctx := t.Context()
	owner, err := s.Auth.Bootstrap(ctx, "owner", "test-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	org := fixtureOrganization(t, s.DB, owner.ID)
	insert("INSERT INTO machine_ownership(machine_id,organization_id,owner_principal_id,visibility) VALUES(?,?,?,'shared')", machine, org, owner.ID)
	ownership, err := s.DB.MachineOwnership(ctx, machine)
	if err != nil {
		t.Fatal(err)
	}
	checks := 0
	identity := func(status int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		request := gitcredentials.Request{Tool: gitcredentials.Identity, Protocol: "https", Host: "github.com"}
		err := s.sharedGitHubCredential(ctx, w, machine, ownership, request, func(context.Context) error {
			checks++
			return nil
		})
		if err != nil || w.Code != status {
			t.Fatalf("shared Git relay returned %d, want %d, %v", w.Code, status, err)
		}
		return w.Body.Bytes()
	}
	identity(http.StatusNoContent)
	insert(`INSERT INTO organization_github_apps(organization_id,app_id,installation_id,account,config_id,private_key)
		VALUES(?,7,11,'fixture','config',X'00')`, org)
	var response gitcredentials.Response
	if err := json.Unmarshal(identity(http.StatusOK), &response); err != nil || response != (gitcredentials.Response{Managed: true}) || checks != 1 {
		t.Fatalf("expected just the managed Git signal after the authority check, got %+v, %v", response, err)
	}
}
