package workerclient

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-platform/internal/hostbound"
	rt "sandbox-platform/internal/runtime"
)

func TestWriteReplyLossPreservesUnknown(t *testing.T) {
	for _, method := range []string{"ApplyLifecyclePolicy", "SubmitNativeResize", "ApplyPrivatePacketWakeRule"} {
		err := workerReplyError(method, io.ErrUnexpectedEOF)
		if !errors.Is(err, rt.ErrUncertain) || !RetryDelivery(err) {
			t.Errorf("%s: lost response error = %v", method, err)
		}
	}
	for _, method := range []string{"GetLifecycleStatus", "QueryNativeResources", "QueryPrivatePacketWakeRule"} {
		if err := workerReplyError(method, io.ErrUnexpectedEOF); errors.Is(err, rt.ErrUncertain) {
			t.Errorf("%s: a lost read became an uncertain mutation: %v", method, err)
		}
	}
	rejected := &Fault{Code: "E_STALE_REVISION"}
	if err := workerReplyError("ApplyPrivatePacketWakeRule", rejected); err != rejected || RetryDelivery(err) {
		t.Fatalf("Worker's definitive refusal was lost: %v", err)
	}
	c := Client{Socket: filepath.Join(t.TempDir(), "missing.sock"), Bundle: "bundle"}
	_, err := c.Resize(context.Background(), "resize", Execution{InstanceID: "instance", IncarnationID: "incarnation", Epoch: 1},
		ResourceChange{Kind: "cpu_grow", CPUs: 2})
	if err == nil || errors.Is(err, rt.ErrUncertain) {
		t.Fatalf("failure before the local send was classified as an uncertain mutation: %v", err)
	}
}

func TestHostBoundCommitRequiresThePreparedGuestCA(t *testing.T) {
	client := Client{Socket: filepath.Join(t.TempDir(), "missing-worker.sock"), Bundle: "bundle"}
	in := HostBoundDeliveryRequest{
		Expected:        Execution{InstanceID: "instance", IncarnationID: "incarnation", Epoch: 1},
		CatalogRevision: 1, MachineRevision: 1, Phase: HostBoundPrepare,
		Bindings: []hostbound.Binding{{
			Ref: strings.Repeat("b", 64), Version: 1, Placeholder: "SMOLVM_SECRET_" + strings.Repeat("a", 64),
			Domains: []string{"approved.example"}, Parts: []string{"headers"}, Value: []byte("isolated-fixture"),
		}},
	}
	key := deliveryKey{socket: client.Socket, bundle: client.Bundle, instance: in.Expected.InstanceID}
	closePrepared := func() {
		activeDeliveries.Lock()
		defer activeDeliveries.Unlock()
		if candidate, exists := activeDeliveries.prepared[key]; exists {
			candidate.proxy.Close()
			delete(activeDeliveries.prepared, key)
		}
	}
	t.Cleanup(closePrepared)
	prepare := func() HostBoundDeliveryReceipt {
		t.Helper()
		out, err := client.ApplyHostBoundDelivery(t.Context(), in)
		if err != nil || !VerifyHostBoundReceipt(in, out) || out.ExpiresAt != nil {
			t.Fatalf("prepare contacted the Worker or returned an active lease: %v", err)
		}
		return out
	}
	initial := prepare()
	if next := prepare(); next.CAPEM != initial.CAPEM {
		t.Fatal("repeat prepare did not preserve the CA")
	}
	active := in
	active.Phase, active.TrustedCA = HostBoundCommit, strings.Repeat("c", 64)
	_, err := client.ApplyHostBoundDelivery(t.Context(), active)
	var fault *Fault
	if !errors.As(err, &fault) || fault.Code != "E_HOST_BOUND_PREPARATION_CHANGED" {
		t.Fatalf("unapproved CA enabled a Worker request: %v", err)
	}
	active.TrustedCA = hostBoundCADigest(initial.CAPEM)
	if _, err := client.ApplyHostBoundDelivery(t.Context(), active); err == nil || !strings.Contains(err.Error(), "missing-worker.sock") {
		t.Fatalf("approved candidate did not reach the Worker transport: %v", err)
	}
	if next := prepare(); next.CAPEM != initial.CAPEM {
		t.Fatal("commit transport failure disposed of the candidate")
	}
	closePrepared()
	if replacement := prepare(); replacement.CAPEM == initial.CAPEM {
		t.Fatal("old prepared CA unexpectedly survived the simulated restart")
	}
	if _, err := client.ApplyHostBoundDelivery(t.Context(), active); !errors.As(err, &fault) || fault.Code != "E_HOST_BOUND_PREPARATION_CHANGED" {
		t.Fatalf("old Guest digest activated a replacement CA: %v", err)
	}
}
