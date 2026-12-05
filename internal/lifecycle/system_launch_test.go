package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type publishedGuestRuntime struct {
	*systemLaunchRuntime
	rt.NativeGuestControl
	probed   chan rt.ExecutionRef
	identity rt.ExecRequest
	exitCode int
}

func (w *publishedGuestRuntime) GuestCapabilities(_ context.Context, ref rt.ExecutionRef) ([]string, error) {
	w.probed <- ref
	return []string{rt.SystemExecStreamCapability}, nil
}

func (w *publishedGuestRuntime) GuestExec(_ context.Context, ref rt.ExecutionRef, request rt.ExecRequest) (rt.ExecResult, error) {
	if ref != w.execution {
		return rt.ExecResult{}, rt.ErrInvalid
	}
	w.identity = request
	return rt.ExecResult{ExitCode: w.exitCode}, nil
}

func (*publishedGuestRuntime) LifecycleWorkerSocket() string { return "/test-worker" }

type publishedGuestTools struct {
	started chan rt.ExecutionRef
	finish  chan struct{}
}

func (*publishedGuestTools) Digest() string { return "test-release" }

func (p *publishedGuestTools) Install(ctx context.Context, _ rt.Adapter, binding registry.Binding, authorize func(context.Context) error) error {
	if err := authorize(ctx); err != nil {
		return err
	}
	p.started <- binding.ExecutionRef()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.finish:
		return nil
	}
}

func TestGuestIdentityOnAutomaticRestore(t *testing.T) {
	ctx := t.Context()
	e, _, _ := nativeForkFixture(t, ctx)
	if _, err := e.DB.DB().ExecContext(ctx, `UPDATE templates SET image_digest='sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
		spec_json='{"boot_mode":"system","root_generation_id":"debian-root"}' WHERE id='t1';
		UPDATE runtime_bindings SET power_state='hibernated' WHERE id='source-bind'`); err != nil {
		t.Fatal(err)
	}
	b, err := e.DB.GetBinding(ctx, "source-bind")
	if err != nil {
		t.Fatal(err)
	}
	b.GuestManagementEvidence = JSON(nativeSSHEvidence{Execution: b.ExecutionRef(), Hostname: "source"})
	ref := b.ExecutionRef()
	ref.ExecutionEpoch++
	ref.IncarnationID = "restored"
	g := &publishedGuestRuntime{systemLaunchRuntime: &systemLaunchRuntime{}, probed: make(chan rt.ExecutionRef, 2)}
	g.execution = ref
	for _, exit := range []int{1, 0} {
		g.exitCode = exit
		x := nativeObservation(b, ref, registry.PowerRunning, "")
		x.Native.VerifiedRestore = true
		e.observeSystemGuest(ctx, b, g, &x, time.Second)
		var proof nativeSSHEvidence
		if err := json.Unmarshal(x.GuestManagementEvidence, &proof); err != nil || proof.Execution != ref {
			t.Fatal(proof, err)
		}
		if <-g.probed != ref || len(g.identity.Command) != 5 || g.identity.Command[4] != "source" {
			t.Fatalf("restore did not recheck the new execution: %v", g.identity)
		}
		if exit != 0 && (x.GuestManagementStatus != "degraded" || proof.ExecStream != nil || proof.Hostname != "") ||
			exit == 0 && (x.GuestManagementStatus != "ready" || proof.ExecStream == nil || proof.Hostname != "source") {
			t.Fatalf("guest exit %d published %s: %+v", exit, x.GuestManagementStatus, proof)
		}
	}
}

type systemLaunchRuntime struct {
	nativePowerRuntime
	acceptFirst bool
	wrongRef    bool
	requests    []rt.LaunchSubmission
}

func (n *systemLaunchRuntime) SystemBoot(context.Context) (rt.Capability, error) {
	return rt.Capability{Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: rt.SystemBootProfile}, nil
}

func (n *systemLaunchRuntime) DiscoverLaunchBinding(context.Context, string) (rt.LaunchBinding, error) {
	return rt.LaunchBinding{InstanceID: n.execution.InstanceID}, nil
}

func (n *systemLaunchRuntime) SubmitLaunch(_ context.Context, input rt.LaunchSubmission) (rt.OperationReceipt, error) {
	n.requests = append(n.requests, input)
	if n.acceptFirst || len(n.requests) > 1 {
		n.receipt = rt.OperationReceipt{OperationID: input.OperationID, Kind: rt.Launch, RequestDigest: input.RequestDigest,
			RouteID: "deep", InstanceID: input.Expected.InstanceID, BundleDigest: n.route.BundleID,
			Phase: "COMPLETED", Decision: "NONE", Revision: 2, Execution: &n.execution}
		if n.wrongRef {
			foreign := n.execution
			foreign.IncarnationID = "unrelated"
			n.receipt.Execution = &foreign
		}
	}
	if len(n.requests) == 1 {
		return rt.OperationReceipt{}, rt.ErrUnavailable
	}
	return n.receipt, nil
}

func (n *systemLaunchRuntime) QueryOperation(_ context.Context, id string) (rt.OperationReceipt, error) {
	if n.receipt.OperationID != id {
		return rt.OperationReceipt{}, &rt.Error{Code: "NOT_FOUND", NativeCode: "E_NOT_FOUND"}
	}
	return n.receipt, nil
}

func (n *systemLaunchRuntime) NativeInventory(ctx context.Context, ref rt.ExecutionRef) (rt.NativeInventory, error) {
	inventory, err := n.nativePowerRuntime.NativeInventory(ctx, ref)
	inventory.Execution.PID, inventory.Execution.PIDStartTime, inventory.Execution.HostBootID = 12, 345, "boot"
	return inventory, err
}

func TestSystemCreateReconcilesLostLaunchResponse(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		acceptFirst, wrongRef bool
		wantSubmissions       int
	}{
		{"accepted", true, false, 1},
		{"absent", false, false, 2},
		{"different registered execution", true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			official := &createRuntime{}
			engine, owner, epoch := runtimeTestEngine(t, ctx, official)
			engine.Config.StateDir = t.TempDir()
			engine.Config.Storage.MinBytes, engine.Config.Storage.MinPercent = 0, 0
			route := rt.BundleRoute{InstanceID: "serve", BundleID: "system-bundle"}
			worker := &systemLaunchRuntime{acceptFirst: tc.acceptFirst, wrongRef: tc.wrongRef}
			worker.route, worker.disposition = route, "RUNNING"
			worker.execution = rt.ExecutionRef{InstanceID: "worker-id", IncarnationID: "vmm-id", ExecutionEpoch: 1}
			engine.runtimes = rt.NewResolver(official, map[rt.BundleRoute]rt.Adapter{route: worker})
			if err := engine.DB.RegisterRuntime(ctx, route, "system-socket", json.RawMessage(`{"guest":{"boot_profiles":["system-debian-v1"]}}`)); err != nil {
				t.Fatal(err)
			}
			tpl := registry.Template{ID: "system", Name: "System", Version: 1, ImageDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", GuestRelease: rt.SystemBootProfile,
				Spec: json.RawMessage(`{"boot_mode":"system","root_generation_id":"debian-root"}`)}
			if err := engine.DB.EnsureTemplate(ctx, tpl); err != nil {
				t.Fatal(err)
			}
			request := Create{Name: "System Machine", TemplateID: tpl.ID, RuntimeInstanceID: route.InstanceID, BootMode: rt.BootSystem, Start: true}
			request.Resources.CPUs, request.Resources.Memory = 2, 1024
			accepted, _, err := engine.DB.Accept(ctx, registry.AcceptRequest{
				Kind: "create", OrganizationID: lifecycleFixtureOrganization(t, ctx, engine.DB, owner), PrincipalID: owner, Epoch: epoch, Key: "system", Scope: "POST /v1/machines", Name: request.Name,
				TemplateID: request.TemplateID, RuntimeInstanceID: route.InstanceID, Request: JSON(request), Heavy: true,
				AdmitRuntime: func(rt.BundleRoute, string) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := engine.drive(ctx, accepted); err != nil {
				t.Fatal(err)
			}
			dispatched, err := engine.DB.GetOperation(ctx, accepted.ID)
			if err != nil || dispatched.State != registry.Observing || dispatched.Effect != registry.EffectUnknown || len(worker.requests) != 1 {
				t.Fatal(dispatched, err)
			}
			sent := worker.requests[0]
			if sent.OperationID != accepted.ID || sent.Expected.ExecutionEpoch != 0 || sent.Expected.IncarnationID != nil ||
				sent.Parameters.BootProfile != rt.SystemBootProfile || sent.Parameters.Init != "/sbin/init" || sent.Parameters.Name != accepted.RuntimeName || sent.Parameters.Hostname != "system-machine" ||
				len(sent.Parameters.Disks) != 1 || sent.Parameters.Disks[0].GenerationID != "debian-root" || sent.Parameters.Disks[0].ReadOnly ||
				sent.Parameters.Disks[0].AttachmentID != accepted.BindingID+"-root" {
				t.Fatalf("invalid submitted System launch: %+v", sent)
			}
			engine = New(engine.DB, engine.runtimes, engine.Config)
			status := "unknown"
			if tc.name == "accepted" {
				// A committed launch drives the first exact-epoch Guest handshake
				// with no HTTP waiter and no periodic monitor running.
				guest := &publishedGuestRuntime{systemLaunchRuntime: worker, probed: make(chan rt.ExecutionRef, 1)}
				engine.runtimes = rt.NewResolver(official, map[rt.BundleRoute]rt.Adapter{route: guest})
				tools := &publishedGuestTools{started: make(chan rt.ExecutionRef, 1), finish: make(chan struct{})}
				engine.GuestTools = tools
				defer func() {
					select {
					case <-tools.finish:
					default:
						close(tools.finish)
					}
				}()
				if err := engine.followOperation(ctx, dispatched.ID); err != nil {
					t.Fatal(err)
				}
				select {
				case ref := <-tools.started:
					if ref != worker.execution {
						t.Fatalf("CLI synchronization addressed the wrong execution: %+v", ref)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the initial Guest handshake did not start CLI synchronization")
				}
				preparing, err := engine.DB.GetBinding(ctx, accepted.BindingID)
				if err != nil || !GuestHostnameApplied(preparing, request.Name) || preparing.GuestManagementStatus != "ready" {
					t.Fatalf("verified Guest Agent readiness was not published: %v (%v)", preparing.GuestManagementStatus, err)
				}
				deadline, stop := context.WithCancel(ctx)
				stop()
				var pending *Failure
				if err := engine.RequireGuestTools(deadline, preparing); !errors.As(err, &pending) || pending.Code != GuestToolsSyncPending {
					t.Fatalf("user command admitted before the tools were ready: %v", err)
				}
				close(tools.finish)
				engine.workers.Wait()
				if err := engine.RequireGuestTools(ctx, preparing); err != nil {
					t.Fatalf("user command blocked after the tools synchronized: %v", err)
				}
				if len(guest.identity.Command) != 5 || guest.identity.Command[4] != "system-machine" {
					t.Fatalf("guest identity command: %q", guest.identity.Command)
				}
				select {
				case ref := <-guest.probed:
					if ref != worker.execution {
						t.Fatalf("probed wrong execution: %+v", ref)
					}
				default:
					t.Fatal("launch publication did not start a Guest handshake")
				}
				binding, err := engine.DB.GetBinding(ctx, accepted.BindingID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := engine.DB.DB().ExecContext(ctx, "UPDATE machines SET name=? WHERE id=?", "Renamed Box", accepted.MachineID); err != nil {
					t.Fatal(err)
				}
				// End the configure step before its background observation runs.
				// The scheduler owns the observation for this execution.
				step, cancel := context.WithCancel(ctx)
				published := false
				p := pendingOperation{publish: func(machine string, ref rt.ExecutionRef) {
					cancel()
					published = true
					engine.observePublishedGuest(ctx, machine, "", ref)
				}}
				(&Job{Engine: engine, Binding: binding}).ObserveRenamedGuest(context.WithValue(step, operationWaitKey{}, &p))
				cancel()
				if !published || guest.identity.Command[4] != "renamed-box" {
					t.Fatalf("rename did not update the running execution: published=%t, command=%q", published, guest.identity.Command)
				}
				select {
				case <-tools.started:
					t.Fatal("renaming the machine synchronized the same execution again")
				default:
				}
				status = "ready"
			} else if err := engine.drive(ctx, dispatched); err != nil {
				t.Fatal(err)
			}
			finished, err := engine.DB.GetOperation(ctx, accepted.ID)
			if err != nil || len(worker.requests) != tc.wantSubmissions || len(official.creates) != 0 {
				t.Fatal(finished, worker.requests, official.creates, err)
			}
			for _, request := range worker.requests {
				if string(JSON(request)) != string(JSON(sent)) {
					t.Fatalf("launch replay changed the durable request: %+v", request)
				}
			}
			machine, err := engine.DB.GetMachine(ctx, accepted.MachineID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wrongRef {
				if finished.State != registry.RecoveryRequired || machine.CurrentBinding != nil {
					t.Fatal(finished, machine)
				}
				return
			}
			binding := machine.CurrentBinding
			if finished.State != registry.Succeeded || finished.Effect != registry.EffectApplied || binding == nil ||
				binding.ExecutionRef() != worker.execution || binding.PowerState != registry.PowerRunning ||
				binding.GuestManagementStatus != status || binding.Availability == "ready" {
				t.Fatal(finished, binding)
			}
			if status == "ready" {
				var proof nativeSSHEvidence
				if err := json.Unmarshal(binding.GuestManagementEvidence, &proof); err != nil || proof.ExecStream == nil ||
					!proof.ExecStream.Supported || proof.ExecStream.Execution != worker.execution || proof.Hostname != "renamed-box" {
					t.Fatal(proof, err)
				}
			}
		})
	}
}
