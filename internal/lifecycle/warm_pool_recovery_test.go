package lifecycle

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type unpublishedWarmWorker struct {
	*warmDrainTestWorker
	evidenceMode string
}

func (*unpublishedWarmWorker) SubmitFork(context.Context, rt.ForkSubmission) (rt.OperationReceipt, error) {
	panic("reconciliation submitted a second Fork")
}

func (w *unpublishedWarmWorker) ForkEvidence(ctx context.Context, q rt.ForkEvidenceQuery) (rt.ForkEvidencePage, error) {
	r := w.receipts[q.OperationID]
	if !q.GuestIdentity || q.Revision != r.Revision {
		panic("unscoped evidence request")
	}
	page := rt.ForkEvidencePage{OperationID: r.OperationID, InstanceID: r.InstanceID, RequestDigest: r.RequestDigest, BundleDigest: r.BundleDigest, Revision: r.Revision}
	switch w.evidenceMode {
	case "empty_page":
		return page, nil
	case "tampered_identity":
		return page, &workerclient.Fault{Code: "E_FENCE_UNPROVEN"}
	}
	ref := rt.ExecutionRef{InstanceID: w.binding.InstanceID, IncarnationID: *w.binding.IncarnationID, ExecutionEpoch: w.binding.ExecutionEpoch}
	inv, err := w.NativeInventory(ctx, ref)
	inv.Execution.PID, inv.Execution.PIDStartTime, inv.Execution.HostBootID = 41, 7, "boot"
	if err != nil {
		return page, err
	}
	if err := json.Unmarshal([]byte(`[{"virtio_type":2,"block":{"capacity_bytes":4096,"managed_attachment":{
		"attachment_id":"a","device_id":"root","role":"root","volume_id":"child-root","generation_id":"g",
		"writable_head_id":"head","grant_id":"writer","execution_epoch":1}}}]`), &inv.Inventory.Devices); err != nil {
		return page, err
	}
	page.Children = []rt.ForkChildWitness{{OperationID: w.launch.OperationID, Observation: rt.LaunchObservation{NativeInventory: inv}}}
	return page, nil
}

func TestWarmClaimRecoveryDoesNotPublishOrReforkAnUnprovenChild(t *testing.T) {
	for _, tc := range []string{"legacy_absent", "legacy_completed", "missing_identity", "empty_page", "tampered_identity"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			engine, source, owner := nativeForkFixture(t, ctx)
			accepted, _, err := engine.DB.Accept(ctx, registry.AcceptRequest{
				Kind: "create", PrincipalID: owner.PrincipalID, Epoch: owner.Epoch, Key: "warm", Scope: "POST /v1/machines",
				Name: "child", TemplateID: "t1", RuntimeInstanceID: source.route.InstanceID,
				Request: JSON(Create{Name: "child", TemplateID: "t1", Start: true}), AdmitRuntime: func(rt.BundleRoute, string) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			b, err := engine.DB.GetBinding(ctx, accepted.BindingID)
			if err != nil {
				t.Fatal(err)
			}
			inc := "unpublished-incarnation"
			worker := &unpublishedWarmWorker{evidenceMode: tc, warmDrainTestWorker: &warmDrainTestWorker{bundle: b.RuntimeBundleID, disposition: "RUNNING", launch: rt.LaunchSubmission{OperationID: "child-op"},
				binding: rt.LaunchBinding{InstanceID: "child-slot", IncarnationID: &inc, ExecutionEpoch: 1}, receipts: map[string]rt.OperationReceipt{}}}
			fork := rt.ForkSubmission{OperationID: accepted.ID + "-warm", Kind: rt.IndependentFork, Expected: source.references["source"]}
			fork.Parameters.Children = []string{b.RuntimeName}
			fork.RequestDigest = nativeForkDigest(fork)
			intent := warmForkIntent{Name: "private", Target: rt.LaunchBinding{InstanceID: "child-slot"}, Fork: fork}
			if !strings.HasPrefix(tc, "legacy") {
				intent.SourceVolumeID, intent.GoldenIdentity = "golden-root", strings.Repeat("1", 32)
			}
			if tc != "legacy_absent" {
				r := worker.receipt(fork.OperationID, fork.Kind, fork.RequestDigest, fork.Expected.ExecutionEpoch, &fork.Expected.IncarnationID)
				r.InstanceID = fork.Expected.InstanceID
				r.Fork = &rt.ForkProgress{OriginalSourceDisposition: "STANDBY", SourceReleased: true, Children: []rt.ForkChildReceipt{{
					Name: b.RuntimeName, InstanceID: "child-slot", IncarnationID: &inc, ExecutionEpoch: 1, Phase: "COMPLETED", OperationID: "child-op",
				}}}
				worker.receipts[r.OperationID] = r
			}
			j := Job{Engine: engine, Runtime: worker, Op: accepted, Binding: b, Intent: Intent{WarmFork: &intent}}
			err = j.StageApply(ctx, "worker_warm_fork", "running", func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,claimed_operation) VALUES('private','{}','{}',?)`, accepted.ID)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			for attempt := 0; attempt < 4 && !j.Op.Terminal(); attempt++ {
				if err := json.Unmarshal(j.Op.Dispatch, &j.Intent); err != nil {
					t.Fatal(err)
				}
				if err := j.driveWarmCreate(ctx, worker); err != nil {
					t.Fatal(err)
				}
				j.Op, err = engine.DB.GetOperation(ctx, accepted.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			var claim string
			if err := engine.DB.ReadDB().QueryRowContext(ctx, `SELECT claimed_operation FROM warm_pool_slots WHERE name='private'`).Scan(&claim); err != nil {
				t.Fatal(err)
			}
			if j.Op.State != registry.Failed || j.Op.Effect != registry.EffectNone || !strings.Contains(string(j.Op.Error), "WARM_IDENTITY_UNPROVEN") || claim != "" {
				t.Fatalf("unsettled warm claim: %#v %q", j.Op, claim)
			}
			want := "stop,retire"
			if tc == "legacy_absent" {
				want = ""
			}
			if strings.Join(worker.calls, ",") != want {
				t.Fatalf("worker cleanup: %v", worker.calls)
			}
		})
	}
}

func TestWarmClaimRequiresCurrentTemplateInstallationAndSourceEpoch(t *testing.T) {
	ctx := t.Context()
	engine, source, owner := nativeForkFixture(t, ctx)
	op, _, err := engine.DB.Accept(ctx, registry.AcceptRequest{Kind: "create", PrincipalID: owner.PrincipalID, Epoch: owner.Epoch,
		Key: "verified", Scope: "POST /v1/machines", Name: "verified", TemplateID: "t1", RuntimeInstanceID: source.route.InstanceID,
		Request: JSON(Create{Name: "verified", TemplateID: "t1", Start: true}), AdmitRuntime: func(rt.BundleRoute, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	b, err := engine.DB.GetBinding(ctx, op.BindingID)
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := engine.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := engine.DB.GetTemplate(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	p := config.WarmPoolProfile{TemplateID: "t1", RuntimeInstanceID: source.route.InstanceID, CPUCount: 1, MemoryMiB: 512}
	engine.Config.WarmPool = []config.WarmPoolProfile{p}
	ready := warmReadyProof{ExecutionRef: source.references["source"], Profile: p, Image: tpl.ImageDigest,
		Installation: ctl.InstallationID, RootVolumeID: "golden-volume", RootGeneration: "generation"}
	launch := rt.LaunchSubmission{Expected: rt.LaunchBinding{InstanceID: ready.InstanceID, ExecutionEpoch: ready.ExecutionEpoch - 1}}
	if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,guest_machine_id)
		VALUES('private',?,?,?,'11111111111111111111111111111111')`, string(JSON(b.BundleRoute())), string(JSON(launch)), ready.IncarnationID); err != nil {
		t.Fatal(err)
	}
	j := Job{Engine: engine, Runtime: source, Op: op, Binding: b}
	request := Create{TemplateID: "t1", Start: true}
	target := rt.LaunchBinding{InstanceID: "fresh-child"}
	params := rt.LaunchParameters{CPUs: 1, MemoryMiB: 512, Disks: []rt.LaunchDisk{{GenerationID: "generation"}}}
	for _, tc := range []string{"legacy_ready", "wrong_image", "old_installation", "replayed_epoch", "wrong_root", "current"} {
		proof := ready
		switch tc {
		case "wrong_image":
			proof.Image = "old-image"
		case "old_installation":
			proof.Installation = "old-installation"
		case "replayed_epoch":
			proof.ExecutionEpoch++
		case "wrong_root":
			proof.RootGeneration = "old-generation"
		}
		if tc != "legacy_ready" {
			if _, err := engine.DB.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET ready_proof=? WHERE name='private'`, string(JSON(proof))); err != nil {
				t.Fatal(err)
			}
		}
		used, err := j.startWarmCreate(ctx, request, target, params)
		if err != nil || used != (tc == "current") {
			t.Fatalf("%s used=%t err=%v", tc, used, err)
		}
	}
	if j.Intent.WarmFork.Fork.Expected != ready.ExecutionRef || j.Intent.WarmFork.SourceVolumeID != ready.RootVolumeID {
		t.Fatalf("source changed at admission: %#v", j.Intent.WarmFork)
	}
}

type goldenGuest struct {
	workerclient.LifecycleControl
	execution workerclient.Execution
	socket    net.Conn
}

func (g goldenGuest) OpenScopedGuest(_ context.Context, execution workerclient.Execution) (net.Conn, error) {
	if execution != g.execution {
		return nil, registry.ErrStaleObservation
	}
	return g.socket, nil
}

func TestGoldenPreparationUsesRootWorkdirOnTheScopedGuestStream(t *testing.T) {
	client, agent := net.Pipe()
	defer agent.Close()
	ref := workerclient.Execution{InstanceID: "golden", IncarnationID: "live", Epoch: 8}
	const identity = "123456789abcdef0123456789abcdef0"
	result := make(chan error, 1)
	go func() {
		id, err := prepareGolden(t.Context(), goldenGuest{execution: ref, socket: client}, ref, "warm_prepare")
		if err == nil && id != identity {
			err = registry.ErrStaleObservation
		}
		result <- err
	}()
	read := func(want string) struct {
		Command []string
		Workdir string
	} { t.Helper(); var frame struct {
		Method  string
		Session struct {
			Command []string
			Workdir string
		}
	}; var n uint32; if err := binary.Read(agent, binary.BigEndian, &n); err != nil {
		t.Fatal(err)
	}; if err := json.NewDecoder(io.LimitReader(agent, int64(n))).Decode(&frame); err != nil {
		t.Fatal(err)
	}; if frame.Method != want {
		t.Fatalf("method %q, want %q", frame.Method, want)
	}; return frame.Session }
	write := func(frame any) {
		t.Helper()
		body, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if err := binary.Write(agent, binary.BigEndian, uint32(len(body))); err != nil {
			t.Fatal(err)
		}
		if _, err := agent.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	read("ping")
	write(map[string]any{"status": "pong", "version": 1, "capabilities": []string{rt.SystemExecStreamCapability}})
	req := read("vm_exec_controlled")
	if req.Workdir != "/" || len(req.Command) != 4 || strings.Join(req.Command[:3], " ") != "/bin/sh -eu -c" || !strings.HasSuffix(req.Command[3], "exec /usr/sbin/smolvm-identity-helper --prepare-warm") {
		t.Fatalf("invalid golden exec: %+v", req)
	}
	write(map[string]string{"status": "started"})
	read("stdin")
	write(map[string]any{"status": "stdout", "data": []byte(identity + "\n")})
	write(map[string]any{"status": "exited", "exit_code": 0})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}
