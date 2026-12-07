package lifecycle

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/volumes"
)

type stubMountGuest struct {
	rt.NativeGuestControl
	lastExec rt.ExecRequest
}

func (s *stubMountGuest) GuestExec(_ context.Context, _ rt.ExecutionRef, req rt.ExecRequest) (rt.ExecResult, error) {
	s.lastExec = req
	return rt.ExecResult{ExitCode: 0}, nil
}

func TestMountSystemVolumeInitializesBlankRWAndProtectsRO(t *testing.T) {
	guest := &stubMountGuest{}
	ref := rt.ExecutionRef{ExecutionEpoch: 3}
	var inv rt.NativeInventory
	if err := json.Unmarshal([]byte(`{
		"inventory": {
			"devices": [
				{"virtio_type": 2, "block": {"capacity_bytes": 2147483648, "read_only": false}},
				{"virtio_type": 2, "block": {"capacity_bytes": 1073741824, "read_only": false, "managed_attachment": {"role": "data", "attachment_id": "vatt_blank", "execution_epoch": 3}}}
			]
		}
	}`), &inv); err != nil {
		t.Fatal(err)
	}
	retryable, err := mountVerifiedSystemVolumes(t.Context(), guest, ref, inv, []volumes.Mount{
		{AttachmentID: "vatt_blank", Path: "/data"},
	})
	if err != nil || retryable {
		t.Fatalf("mountVerifiedSystemVolumes rw failed: retryable=%v err=%v", retryable, err)
	}
	if len(guest.lastExec.Command) < 8 {
		t.Fatalf("unexpected guest exec command: %#v", guest.lastExec.Command)
	}
	script := guest.lastExec.Command[2]
	if !strings.Contains(script, "mkfs.ext4") || !strings.Contains(script, `test "$mode" = rw`) {
		t.Fatalf("mount script must initialize verified blank rw disks only: %s", script)
	}
	if !strings.Contains(script, "expected a filesystem on the data disk or one partition") {
		t.Fatalf("mount script must preserve refusal for non-blank unformatted disks: %s", script)
	}
	if guest.lastExec.Command[4] != "/dev/vdb" || guest.lastExec.Command[5] != "/data" || guest.lastExec.Command[6] != "rw" {
		t.Fatalf("unexpected mount args: %#v", guest.lastExec.Command[4:])
	}
}
