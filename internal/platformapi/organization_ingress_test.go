package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sandbox-platform/internal/registry"
)

type organizationDNSFixture struct {
	fixtureCNAME
	txt map[string][]string
}

func (f organizationDNSFixture) LookupTXT(_ context.Context, host string) ([]string, error) {
	records, ok := f.txt[host]
	if !ok {
		return nil, errors.New("no organization TXT record")
	}
	return records, nil
}

func TestOrganizationWildcardOwnershipAndDNS(t *testing.T) {
	s, mid, exec := testIngressServer(t)
	s.ingress.domainIssuer = &localDomainCA{}
	ctx := t.Context()
	owner, err := s.Auth.Bootstrap(ctx, "owner", "test-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	token := issueScopedToken(t, s, s.DB, owner, "organization-domain-test", owner.Scope)
	org, err := s.DB.CurrentOrganization(ctx, owner.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO organizations(id,name,created_at) VALUES('secondary','Secondary',0)")
	exec("INSERT INTO organization_members(organization_id,principal_id,role,created_at) VALUES('secondary',?,'owner',0)", owner.ID)
	exec("INSERT INTO machine_ownership(machine_id,organization_id,owner_principal_id,visibility) VALUES(?,?,?,'private')", mid, org.ID, owner.ID)
	exec("INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash) VALUES('binding',?,1,'runtime','current','ns-fixture','fixture')", mid)
	exec("UPDATE machines SET current_binding_id='binding' WHERE id=?", mid)
	control, err := s.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(method, domain, scope, key string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, s.Config.API.PublicOrigin+"/v1/organization/domains/"+domain, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set(OrganizationHeader, scope)
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s returned %d, expected %d: %s", domain, w.Code, status, w.Body.String())
		}
		return w
	}
	const zone = "vanity.example.test"
	claim := mutate("PUT", zone, org.ID, "claim", http.StatusOK)
	var out struct {
		Records []domainDNSRecord `json:"dns_records"`
	}
	if err := json.Unmarshal(claim.Body.Bytes(), &out); err != nil || len(out.Records) != 2 {
		t.Fatal("wildcard DNS plan missing", err)
	}
	mutate("PUT", "sub."+zone, "secondary", "child-claim", http.StatusConflict)
	mutate("PUT", zone, "secondary", "foreign-claim", http.StatusConflict)
	mutate("PUT", "example.test", "secondary", "ancestor-claim", http.StatusBadRequest)
	dns := organizationDNSFixture{fixtureCNAME: fixtureCNAME{}, txt: map[string][]string{}}
	name := "verify-" + strings.TrimPrefix(out.Records[1].Value, "sandbox-organization-") + "." + zone + "."
	dns.fixtureCNAME[name] = out.Records[0].Value
	s.checkOrganizationDomains(ctx, dns)
	if _, active := s.organizationWebHost(ctx, "app."+zone); active {
		t.Fatal("wildcard was active before TXT verification")
	}
	dns.txt[out.Records[1].Name+"."] = []string{out.Records[1].Value}
	s.checkOrganizationDomains(ctx, dns)
	route, active := s.organizationWebHost(ctx, "app."+zone)
	if !active || route.Machine != mid {
		t.Fatalf("wildcard did not route to the organization machine: %+v", route)
	}
	if _, active := s.organizationWebHost(ctx, "missing."+zone); active {
		t.Fatal("an unpublished machine acquired a wildcard route")
	}
	mutate("DELETE", zone, org.ID, "remove", http.StatusNoContent)
	if _, active := s.organizationWebHost(ctx, "app."+zone); active {
		t.Fatal("removed wildcard was still routable")
	}
}

func TestOrganizationVPNPublicIngressReturnsUnknownHost(t *testing.T) {
	s, mid, exec := testIngressServer(t)
	ctx := t.Context()
	owner, err := s.Auth.Bootstrap(ctx, "owner", "test-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	token := issueScopedToken(t, s, s.DB, owner, "organization-vpn-test", owner.Scope)
	org, err := s.DB.CurrentOrganization(ctx, owner.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO machine_ownership(machine_id,organization_id,owner_principal_id,visibility) VALUES(?,?,?,'shared')", mid, org.ID, owner.ID)
	exec("INSERT INTO organization_vpn(organization_id,provider,interface,address,management_url,config_id) VALUES(?,'netbird','wt0','100.90.0.4','https://netbird.example.test','test-vpn')", org.ID)
	host := machineWebHost(mid, s.Config.Gateway.AppsDomain)
	request := func(host string, entrance organizationVPN) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "https://"+host+"/", nil)
		r.Header.Set("X-Forwarded-For", "100.90.0.10")
		if entrance.ID != "" {
			r = r.WithContext(context.WithValue(r.Context(), vpnContextKey{}, entrance))
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	out := request(host, organizationVPN{})
	missing := request("x."+s.Config.Gateway.AppsDomain, organizationVPN{})
	if out.Code != 404 || missing.Code != out.Code || missing.Body.String() != out.Body.String() {
		t.Fatal("outside client could distinguish the private machine", out.Code, out.Body.String(), missing.Code)
	}
	vpn, err := s.vpnForMachine(ctx, mid)
	if err != nil || vpn.Provider != "netbird" || vpn.ManagementURL != "https://netbird.example.test" {
		t.Fatal("NetBird ingress settings missing", vpn, err)
	}
	if err := s.checkMachineVPN(ctx, mid, vpn); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE organization_vpn SET provider='tailscale',config_id='other-vpn' WHERE organization_id=?", org.ID)
	if err := s.checkMachineVPN(ctx, mid, vpn); !errors.Is(err, registry.ErrNotFound) {
		t.Fatal("old VPN listener remained authorized after switching", err)
	}
	mgmt := httptest.NewRequest("GET", s.Config.API.PublicOrigin+"/v1/control", nil)
	mgmt.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, mgmt)
	if w.Code != http.StatusOK {
		t.Fatal("VPN policy blocked the management API", w.Code, w.Body.String())
	}
}
