package platformapi

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/hostbound"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
)

type hostBoundReconcileRuntime struct {
	rt.Adapter
	rt.NativeGuestControl
	proxy       *hostbound.Delivery
	trusted     map[string]bool
	events      []string
	publishedCA string
	failInstall bool
	loseReply   bool
}

func (f *hostBoundReconcileRuntime) ApplyHostBoundDelivery(_ context.Context, in workerclient.HostBoundDeliveryRequest) (workerclient.HostBoundDeliveryReceipt, error) {
	f.events = append(f.events, in.Phase)
	out := workerclient.HostBoundDeliveryReceipt{
		Expected: in.Expected, CatalogRevision: in.CatalogRevision, MachineRevision: in.MachineRevision,
	}
	if in.Phase == workerclient.HostBoundPrepare && f.proxy == nil {
		proxy, err := hostbound.Open(in.Bindings, nil)
		if err != nil {
			return out, err
		}
		f.proxy = proxy
	}
	if len(in.Bindings) == 0 {
		f.publishedCA = ""
		return out, nil
	}
	out.CAPEM = f.proxy.CA
	if in.Phase == workerclient.HostBoundCommit {
		if !f.trusted[in.TrustedCA] {
			return out, errors.New("Guest has no matching CA")
		}
		f.publishedCA = in.TrustedCA
		if f.loseReply {
			f.loseReply = false
			return out, rt.ErrUncertain
		}
		expiry := time.Now().Add(time.Minute)
		out.ExpiresAt = &expiry
	}
	return out, nil
}

func (f *hostBoundReconcileRuntime) GuestExec(_ context.Context, _ rt.ExecutionRef, req rt.ExecRequest) (rt.ExecResult, error) {
	switch req.Command[2] {
	case guestInstallHostBoundCA:
		f.events = append(f.events, "install")
		if f.failInstall {
			return rt.ExecResult{ExitCode: 1}, nil
		}
		if f.proxy == nil || req.Stdin != f.proxy.CA {
			return rt.ExecResult{}, errors.New("Guest received a different proposal")
		}
		f.trusted[req.Command[4]] = true
	case guestPruneHostBoundCAs:
		f.events = append(f.events, "prune")
		keep := req.Command[4]
		if keep != "" && keep != f.publishedCA {
			return rt.ExecResult{}, errors.New("Guest would lose trust for the published CA")
		}
		for digest := range f.trusted {
			if digest != keep {
				delete(f.trusted, digest)
			}
		}
	}
	return rt.ExecResult{}, nil
}

func TestHostBoundApprovalSurvivesLostCommitAndRestarts(t *testing.T) {
	ctx, state := t.Context(), t.TempDir()
	db, err := registry.Open(ctx, filepath.Join(state, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	if err := db.RegisterRuntime(ctx, route, "/fixture/runtime", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('template','fixture',1,'x','{}','{}');
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('machine','fixture','template',1,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state)
		VALUES('binding','machine',1,'fixture','current','task','spec','serve','bundle','object','incarnation',1,'running');
		UPDATE machines SET current_binding_id='binding' WHERE id='machine'`); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.StateDir = state
	f := &hostBoundReconcileRuntime{trusted: make(map[string]bool)}
	t.Cleanup(func() {
		if f.proxy != nil {
			f.proxy.Close()
		}
	})
	newServer := func() *Server {
		engine := lifecycle.New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: f}), cfg)
		return New(engine, &snapshots.Catalog{DB: db, Stage: state}, nil)
	}
	s := newServer()
	owner, err := s.Auth.Bootstrap(ctx, "owner", "test password for host-bound delivery")
	if err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "machine")
	if _, err := db.DB().ExecContext(ctx, "UPDATE machine_ownership SET visibility='shared' WHERE machine_id='machine'"); err != nil {
		t.Fatal(err)
	}
	store := s.environmentStore()
	store.OrganizationID = fixtureOrganization(t, db, owner.ID)
	m, err := db.GetMachine(ctx, "machine")
	if err != nil {
		t.Fatal(err)
	}
	b := *m.CurrentBinding
	setDomains := func(revision int64, domains ...string) (environment.Revision, []environment.HostBoundReference) {
		t.Helper()
		tx, err := db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, err = store.Change(ctx, tx, revision, environment.Change{
			Reference: environment.Reference{Kind: environment.Secret, Scope: environment.Global, Name: "TOKEN"},
			Action:    "set", Value: "synthetic-host-bound-fixture",
			HostBound: &environment.HostBoundOptions{Domains: domains, ReplaceIn: []string{"headers"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		rev, refs, err := s.environmentStore().HostBoundPlan(ctx, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		return rev, refs
	}
	assertEvents := func(want ...string) {
		t.Helper()
		if !slices.Equal(f.events, want) {
			t.Fatalf("host-bound events %v, want %v", f.events, want)
		}
		f.events = nil
	}

	rev, refs := setDomains(1, "one.example.test")
	f.failInstall = true
	var failure *lifecycle.Failure
	if _, err := s.reconcileHostBoundEnvironment(ctx, b, rev, refs, true, false); !errors.As(err, &failure) || failure.Code != "HOST_BOUND_GUEST_TRUST_FAILED" {
		t.Fatalf("expected Guest install failure, got %v", err)
	}
	assertEvents("prepare", "install")
	if trust, err := s.readHostBoundTrust(ctx, b); err != nil || trust.digest != "" {
		t.Fatalf("failed Guest install recorded trust %+v, %v", trust, err)
	}

	f.failInstall, f.loseReply = false, true
	if _, err := s.reconcileHostBoundEnvironment(ctx, b, rev, refs, true, false); err == nil {
		t.Fatal("lost Worker reply reported success")
	}
	assertEvents("prepare", "install", "commit")
	first := f.publishedCA
	if trust, err := s.readHostBoundTrust(ctx, b); err != nil || trust.digest != first || trust.workerConfirmed || !trust.allows([]string{"one.example.test"}) {
		t.Fatalf("lost reply lost pending approved scope %+v, %v", trust, err)
	}

	f.proxy.Close()
	f.proxy = nil
	s = newServer()
	if err := s.refreshMachineHostBoundTrust(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	assertEvents("prepare", "install", "commit", "prune")
	if trust, err := s.readHostBoundTrust(ctx, b); err != nil || !trust.workerConfirmed ||
		trust.digest == first || trust.digest != f.publishedCA || f.trusted[first] || !f.trusted[trust.digest] {
		t.Fatalf("recovery did not verify and publish replacement CA %+v, %v", trust, err)
	}

	_, _ = setDomains(rev.Catalog, "one.example.test", "two.example.test")
	if err := s.refreshMachineHostBoundTrust(ctx, m.ID); !errors.As(err, &failure) || failure.Code != "HOST_BOUND_GUEST_TRUST_REQUIRED" {
		t.Fatalf("unapproved scope extension accepted: %v", err)
	}
	assertEvents("commit")
	if f.publishedCA != "" {
		t.Fatal("unapproved scope extension left an active policy")
	}
}
