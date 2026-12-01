package tasks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestManagedSnapshotBarrierSurvivesManagerAndRejectsAnotherCapture(t *testing.T) {
	source := Binding{MachineID: "source", Namespace: "source-ns", Nonce: "source-nonce", Generation: 1}
	target := Binding{MachineID: "target", Namespace: "target-ns", Nonce: "target-nonce", Generation: 1}
	m := &manager{j: journal{t.TempDir()}, binding: &source}
	if err := m.setBinding(source); err != nil {
		t.Fatal(err)
	}
	prepared, err := m.handle(context.Background(), Request{Method: "prepare_managed_snapshot", OperationID: "op_saved", Binding: &source})
	if err != nil || prepared.Capture == nil || prepared.Capture.Purpose != ManagedSnapshotCapturePurpose || !prepared.Capture.Ready {
		t.Fatal("capture barrier was not prepared", prepared, err)
	}
	digest := prepared.Capture.Digest()
	var copied Capture
	if err := readJSON(m.barrierPath(), &copied); err != nil || copied.Digest() != digest {
		t.Fatal("barrier scope was not persisted", copied, err)
	}
	m.barrier = &copied

	unsuitable := Request{Method: "complete_managed_snapshot", OperationID: "op_restore", CaptureOperationID: "op_other_saved",
		CaptureDigest: digest, Source: &source, Binding: &target}
	if _, err := m.handle(context.Background(), unsuitable); err == nil {
		t.Fatal("different captured Operation was accepted")
	}
	unsuitable.CaptureOperationID, unsuitable.CaptureDigest = copied.OperationID, "wrong-digest"
	if _, err := m.handle(context.Background(), unsuitable); err == nil || *m.binding != source {
		t.Fatal("different frozen barrier replaced the binding", err)
	}
	unsuitable.CaptureDigest = digest
	adopted, err := m.handle(context.Background(), unsuitable)
	if err != nil || adopted.Binding == nil || *adopted.Binding != target || m.barrier != nil {
		t.Fatal("valid capture did not transition to the restored binding", adopted, err)
	}
	var restored Binding
	if err := readJSON(filepath.Join(m.j.root, "binding.json"), &restored); err != nil || restored != target {
		t.Fatal("target binding was not durable", restored, err)
	}
	if _, err := os.Stat(m.barrierPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("restored capture kept its barrier", err)
	}
	restarted := &manager{j: m.j, binding: &restored}
	replayed, err := restarted.handle(context.Background(), unsuitable)
	if err != nil || replayed.Binding == nil || *replayed.Binding != target {
		t.Fatal("restored binding receipt did not survive Task manager restart", replayed, err)
	}
	if _, err := restarted.handle(context.Background(), Request{Method: "prepare_managed_snapshot", OperationID: "op_saved",
		Binding: &target, CaptureDigest: digest}); err == nil || restarted.barrier != nil {
		t.Fatal("verification recreated a missing barrier", err)
	}
}
