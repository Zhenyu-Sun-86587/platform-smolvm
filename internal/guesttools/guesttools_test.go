package guesttools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"sandbox-platform/internal/buildinfo"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestLoadInstalledRelease(t *testing.T) {
	dir := t.TempDir()
	platformd := filepath.Join(dir, "platformd")
	if release, err := LoadInstalled(platformd); release != nil || err != nil {
		t.Fatalf("installation without a receipt: %v, %v", release, err)
	}
	cli := make([]byte, 32<<20)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(cli)
	if err := os.WriteFile(filepath.Join(dir, "sandboxctl"), cli, 0755); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(dir, buildinfo.GuestClientChecksumFile)
	if err := os.WriteFile(receipt, []byte(fmt.Sprintf("%064x\n", 0)), 0644); err != nil {
		t.Fatal(err)
	}
	if release, err := LoadInstalled(platformd); release != nil || err == nil {
		t.Fatal("accepted a release with a mismatched guest CLI checksum")
	}
	want := fmt.Sprintf("%x", sha256.Sum256(cli))
	if err := os.WriteFile(receipt, []byte(want+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	adapter := []byte("release guest adapter")
	if err := os.WriteFile(filepath.Join(dir, "sandbox-agent-session"), adapter, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, buildinfo.GuestAdapterChecksumFile), []byte(fmt.Sprintf("%x\n", sha256.Sum256(adapter))), 0644); err != nil {
		t.Fatal(err)
	}
	release, err := LoadInstalled(platformd)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(release.payload))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	files := tar.NewReader(reader)
	if h, err := files.Next(); err != nil || h.Name != "sandboxctl" || h.Mode != 0755 {
		t.Fatalf("invalid release binary header: %v (%v)", h, err)
	}
	digest := sha256.New()
	if got, err := io.Copy(digest, files); err != nil || got != int64(len(cli)) || fmt.Sprintf("%x", digest.Sum(nil)) != want {
		t.Fatal("compressed payload does not preserve the release CLI")
	}
	for {
		header, err := files.Next()
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == "sandbox-agent-session" {
			body, err := io.ReadAll(files)
			if err != nil || header.Mode != 0755 || !bytes.Equal(body, adapter) {
				t.Fatal("compressed payload does not preserve the release agent adapter")
			}
			break
		}
	}
}

type installedGuest struct {
	rt.Adapter
	rt.NativeGuestControl
	calls int
	ref   rt.ExecutionRef
}

func (g *installedGuest) GuestExec(_ context.Context, ref rt.ExecutionRef, _ rt.ExecRequest) (rt.ExecResult, error) {
	g.calls++
	g.ref = ref
	return rt.ExecResult{Stdout: []byte("current\n")}, nil
}

func TestInstalledGuestSkipsFileTransfer(t *testing.T) {
	guest := &installedGuest{}
	binding := registry.Binding{RuntimeInstanceObjectID: "object", IncarnationID: "incarnation", ExecutionEpoch: 3}
	release := &Release{digest: "receipt"}
	if err := release.Install(t.Context(), guest, binding, context.Context.Err); err != nil {
		t.Fatal(err)
	}
	if guest.calls != 1 || guest.ref != binding.ExecutionRef() {
		t.Fatalf("checked %d times on execution %v", guest.calls, guest.ref)
	}
}
