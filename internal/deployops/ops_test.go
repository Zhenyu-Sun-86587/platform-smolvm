package deployops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-platform/internal/buildinfo"
)

func TestGuestArtifactReceiptOnlyUsesThisRelease(t *testing.T) {
	artifacts, installed := t.TempDir(), t.TempDir()
	cli := "sandboxctl"
	adapter := "sandbox-agent-session"
	for _, name := range []string{cli, adapter} {
		if err := os.WriteFile(filepath.Join(artifacts, name), []byte(name+" fixture"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	e := engine{art: artifacts}
	if err := e.installConsoleClient(installed); err != nil {
		t.Fatal(err)
	}
	for name, receipt := range map[string]string{cli: buildinfo.GuestClientChecksumFile, adapter: buildinfo.GuestAdapterChecksumFile} {
		body, err := os.ReadFile(filepath.Join(installed, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := read(filepath.Join(installed, receipt)); got != fmt.Sprintf("%x", sha256.Sum256(body)) {
			t.Fatalf("receipt for %s %q differs from installed bytes", name, got)
		}
	}
	if err := os.Remove(filepath.Join(artifacts, adapter)); err != nil {
		t.Fatal(err)
	}
	if err := e.installConsoleClient(installed); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(installed, buildinfo.GuestAdapterChecksumFile)); err != nil || len(body) != 0 {
		t.Fatalf("old layer still advertises a guest adapter: %q (%v)", body, err)
	}
}

func TestRecommend(t *testing.T) {
	for _, v := range []struct {
		k, c      bool
		ram, disk uint64
		want      string
	}{{true, true, 2048, 8, All}, {false, true, 8192, 20, Control}, {true, false, 8192, 20, Control}, {true, true, 2047, 20, Control}, {true, true, 8192, 7, Control}} {
		h := Host{KVM: v.k, Cgroup: v.c, FreeRAM: v.ram, FreeDisk: v.disk}
		if got := h.Recommend(); got != v.want {
			t.Fatalf("%+v: %s", v, got)
		}
	}
}
func TestKernelCapabilities(t *testing.T) {
	abi := "abi_id=smolvm_cow_v1\nsyscall_nr=500"
	for _, tc := range []struct{ abi, f, want string }{{"", "", "Stock"}, {abi, "", "CoW v1"}, {abi, "pmd_2mb=0", "CoW v1"}, {abi, "pmd_2mb=1", "CoW 2MB PMD"}, {abi, "features=ksm,pmd_cow", "CoW 2MB PMD"}, {"abi_id=smolvm_cow_v1\nsyscall_nr=501", "pmd", "Stock"}} {
		if got := KernelMode(tc.abi, tc.f); got != tc.want {
			t.Fatal(tc, got)
		}
	}
}
func TestCredentialsAndAddress(t *testing.T) {
	for _, v := range []string{"", "🔒密码长度足够八位", " with spaces "} {
		if e := CheckPassword(v); e != nil {
			t.Fatal(e)
		}
	}
	for _, v := range []string{"系統", "1234567", "a\npassword"} {
		if CheckPassword(v) == nil {
			t.Fatal(v)
		}
	}
	a, e := NewPassword()
	b, x := NewPassword()
	if e != nil || x != nil || a == b || len(a) < 32 {
		t.Fatal("password generation")
	}
	for k, w := range map[string]string{"host.example": "https://host.example:8443", "::1": "https://[::1]:8443", "[::1]:9443": "https://[::1]:9443", "https://example.test": "https://example.test"} {
		v, e := Address(k, "0.0.0.0:8443")
		if e != nil || v != w {
			t.Fatal(k, v, e)
		}
	}
}
func TestMemoryInvariantsInPlanAndActualUnits(t *testing.T) {
	o := Defaults()
	o.Command = All
	o.Dry = true
	p, err := BuildPlan(o, Host{IP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	var details string
	for _, s := range p.Steps {
		details += s.Detail
	}
	slice, err := unitFiles.ReadFile("units/smolvmdeep.slice")
	if err != nil || !strings.Contains(string(slice), "\nMemoryHigh=infinity\n") {
		t.Fatal("slice")
	}
	var b bytes.Buffer
	err = unitTemplates.ExecuteTemplate(&b, "deepfork-resourced.service", struct {
		Options
		HugeBit, KSMBit, AdminUID, KVMGID int
	}{Options: o})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"SMOLVM_WORKER_HUGEPAGE_2MB=0", "SMOLVM_WORKER_KSM_TRUSTED=0"} {
		if !strings.Contains(details, s) || !strings.Contains(b.String(), s) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"VCPU", "MEMORY", "STORAGE"} {
		if !strings.Contains(b.String(), "SMOLVM_WORKER_"+s+"_OVERSUB_RATIO=16") {
			t.Fatal(s)
		}
	}
	var events []Event
	_, err = p.Execute(context.Background(), func(e Event) { events = append(events, e) })
	if err != nil || len(events) != 2*len(p.Steps) {
		t.Fatal(events, err)
	}
}
func TestLegacyInstallationAndPreservedData(t *testing.T) {
	o := Defaults()
	base := t.TempDir()
	o.Install = base + "/binroot"
	o.Etc = base + "/config"
	o.Data = base + "/state"
	o.Run = base + "/run"
	if h := Probe(context.Background(), o); h.Role != "" {
		t.Fatal(h.Role)
	}
	os.MkdirAll(o.Etc, 0755)
	os.WriteFile(o.Etc+"/platform.yaml", []byte("api:\n  public_origin: https://legacy:8443\n"), 0644)
	if h := Probe(context.Background(), o); h.Role != "" {
		t.Fatal("uninstall with kept data must route to installer")
	}
	os.MkdirAll(filepath.Join(o.Install, "bin"), 0755)
	os.WriteFile(o.Install+"/bin/platformd", []byte("fixture"), 0755)
	if h := Probe(context.Background(), o); h.Role != Control || h.Origin != "https://legacy:8443" || len(h.SHA) != 64 {
		t.Fatal(h)
	}
	os.MkdirAll(o.Install+"/runtime", 0755)
	os.WriteFile(o.Install+"/runtime/smolvm-resourced", nil, 0755)
	if h := Probe(context.Background(), o); h.Role != All {
		t.Fatal(h.Role)
	}
}

func TestUpgradeOnlyRefreshesMatchingRuntimePins(t *testing.T) {
	old := releaseIdentity{Digest: "old"}
	old.Contracts.Reader = "old-reader"
	next := releaseIdentity{Digest: "new"}
	next.Contracts.Reader = "new-reader"
	raw := []byte(`{"runtime":{"custom":[{"manifest":"/runtime/manifest","bundle_digest":"old","state_reader_id":"old-reader","socket":"/run/serve"}]},"nodes":[{"bundle_digest":"remote"}],"gateway":{"apps_domain":"example.test"}}`)
	updated, err := updatedPins(raw, "/runtime/manifest", old, next)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"bundle_digest": "new"`, `"state_reader_id": "new-reader"`, `"socket": "/run/serve"`, `"bundle_digest": "remote"`, `"apps_domain": "example.test"`} {
		if !strings.Contains(string(updated), want) {
			t.Fatalf("missing %s: %s", want, updated)
		}
	}
	if same, err := updatedPins(raw, "/other/manifest", old, next); err != nil || same != nil {
		t.Fatal("unrelated routes must retain exact config bytes")
	}
	if _, err := updatedPins(raw, "/runtime/manifest", next, old); err == nil {
		t.Fatal("mismatching operator pins")
	}
}

func TestArmedKernel(t *testing.T) {
	boot := t.TempDir()
	if err := os.Mkdir(filepath.Join(boot, "grub"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0700); err != nil {
			t.Fatal(err)
		}
	}
	probe := func(want string) {
		t.Helper()
		if got := armedKernel(context.Background(), boot); got != want {
			t.Fatalf("armed kernel %q, want %q", got, want)
		}
	}
	env := filepath.Join(boot, "grub/grubenv")
	entry := "gnulinux-advanced-1234>gnulinux-" + KernelRelease + "-advanced-1234"
	block := "# GRUB Environment Block\n"
	write(env, block+"next_entry="+entry+"\n#####")
	probe("") // GRUB entry without an installed image
	write(filepath.Join(boot, "vmlinuz-"+KernelRelease), "kernel")
	probe(KernelRelease)
	for _, setting := range []string{"next_entry=", "saved_entry=" + entry,
		"next_entry=" + strings.Replace(entry, KernelRelease, "6.8-stock", 1),
		"next_entry=" + strings.Replace(entry, KernelRelease, KernelRelease+"-debug", 1)} {
		write(env, block+setting+"\n#####")
		probe("")
	}
	write(filepath.Join(os.Getenv("PATH"), "grub-editenv"), "#!/bin/sh\n[ \"$1\" = '"+env+"' ] && [ \"$2\" = list ] && echo 'next_entry="+entry+"'\n")
	probe(KernelRelease)
}

func TestPrematureKernelActions(t *testing.T) {
	for _, lang := range []string{"zh", "en"} {
		for _, o := range []Options{{Verify: true}, {Promote: true, Apply: true}} {
			o.Lang = lang
			e := engine{o: o, h: Host{Kernel: "6.8.0-151-generic", ArmedKernel: KernelRelease}}
			want := T(lang, "Run sudo reboot to boot ", "请先执行 sudo reboot 进入 ") + KernelRelease
			if err := e.kernel(); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%+v: %v", o, err)
			}
		}
	}
}
