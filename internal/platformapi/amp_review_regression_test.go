package platformapi

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"sandbox-platform/internal/registry"
)

func TestAuthorizationWatchWakesOnRoutingAndServiceMutations(t *testing.T) {
	s, mid, _ := testIngressServer(t)
	ctx := t.Context()

	assertWakes := func(name string, trigger func()) {
		t.Helper()
		ch, release := s.DB.Watch("authorization")
		defer release()
		trigger()
		select {
		case <-ch:
		case <-time.After(200 * time.Millisecond):
			t.Fatalf("%s did not wake authorization watch", name)
		}
	}

	assertWakes("notifyVPN", func() {
		s.notifyVPN()
	})
	assertWakes("notifyRawIngress", func() {
		s.notifyRawIngress()
	})
	assertWakes("service_event_commit", func() {
		if err := s.DB.Write(ctx, func(tx *sql.Tx) error {
			return registry.AppendEvent(ctx, tx, "service", mid, "", map[string]string{"service_id": "svc_1"}, false)
		}); err != nil {
			t.Fatal(err)
		}
	})
	assertWakes("maintenance_event_commit", func() {
		if err := s.DB.Write(ctx, func(tx *sql.Tx) error {
			return registry.AppendEvent(ctx, tx, "maintenance", "", "", map[string]bool{"maintenance": true}, true)
		}); err != nil {
			t.Fatal(err)
		}
	})
}

type stubOrgDNSResolver struct{}

func (stubOrgDNSResolver) LookupTXT(context.Context, string) ([]string, error) {
	return nil, nil
}
func (stubOrgDNSResolver) LookupCNAME(context.Context, string) (string, error) {
	return "", nil
}

func TestOrganizationDomainReconcilerStaysActiveWithOrgDomainsOnly(t *testing.T) {
	s, _, execSQL := testIngressServer(t)
	ctx := t.Context()
	if s.checkOrganizationDomains(ctx, stubOrgDNSResolver{}) {
		t.Fatal("expected false when organization_domains is empty")
	}
	execSQL("INSERT INTO organizations(id,name,created_at) VALUES('org_test','Test',1)")
	execSQL("INSERT INTO organization_domains(host,organization_id,claim_id,verified) VALUES('org.example.test','org_test','sandbox-organization-1',0)")
	if !s.checkOrganizationDomains(ctx, stubOrgDNSResolver{}) {
		t.Fatal("expected true when organization_domains has an entry")
	}
}

func TestNextAutomationWaitUsesExactDueDeadline(t *testing.T) {
	s, mid, execSQL := testIngressServer(t)
	ctx := t.Context()
	now := time.UnixMilli(1_700_000_000_000).UTC()
	if got := s.nextAutomationWait(ctx, now); got != 30*time.Second {
		t.Fatalf("empty automation wait = %v, want 30s", got)
	}
	dueSoon := now.Add(4 * time.Second).UnixMilli()
	execSQL(`INSERT INTO automation_jobs(id,machine_id,entry_path,generation,state,run_id,next_wake_at,body)
		VALUES('job_1',?,'/work/a.mjs',1,'ready','run_1',?,'{"enabled":true}')`, mid, dueSoon)
	if got := s.nextAutomationWait(ctx, now); got != 4*time.Second {
		t.Fatalf("scheduled automation wait = %v, want 4s", got)
	}
}
