package lifecycle

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	rt "sandbox-platform/internal/runtime"
)

func TestSanitizeGuestHostname(t *testing.T) {
	for input, want := range map[string]string{
		"quiet-ridge": "quiet-ridge", "brisk-ridge-fork": "brisk-ridge-fork",
		"misty-fjord-59c9d5": "misty-fjord-59c9d5", "My Dev Box 01": "my-dev-box-01",
		"-- A_./界  B ---": "a-b", "": "sandbox", "💻": "sandbox", "0": "0",
		strings.Repeat("A", 80):            strings.Repeat("a", 63),
		strings.Repeat("b", 62) + " + box": strings.Repeat("b", 62),
	} {
		if got := SanitizeGuestHostname(input); got != want {
			t.Errorf("hostname(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestGuestHostnameReconciliation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("exercises the Debian guest shell script")
	}
	dir := t.TempDir()
	write := func(file, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0755); err != nil {
			t.Fatal(err)
		}
	}
	check := func(file, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want %q", file, got, err, want)
		}
	}
	write("kernel", "pool-child\n")
	write("hostname", "pool-child\n")
	write("hosts", "127.0.0.1 localhost\n127.0.1.1 pool-child alias\n127.0.1.1 duplicate\n")
	// Substitute only the guest filesystem and the privileged sethostname call.
	script := strings.NewReplacer("/proc/sys/kernel/hostname", "./kernel", "/etc", ".").Replace(setGuestHostname)
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	write("bin/hostname", "#!/bin/sh\nprintf '%s\\n' \"$1\" >\"$FIXTURE/kernel\"\n")
	write("bin/hostnamectl", "#!/bin/sh\ntouch \"$FIXTURE/hostnamed-activated\"\n")
	run := func() {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-ec", script, "identity", "my-box")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "FIXTURE="+dir, "PATH="+bin+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("reconcile: %s: %v", out, err)
		}
		check("kernel", "my-box\n")
		check("hostname", "my-box\n")
		check("hosts", "127.0.0.1 localhost\n127.0.1.1 my-box\n")
		if _, err := os.Stat(filepath.Join(dir, "hostnamed-activated")); !os.IsNotExist(err) {
			t.Fatal("reconciliation invoked hostnamectl")
		}
	}
	run()
	info := func(file string) os.FileInfo {
		t.Helper()
		st, err := os.Stat(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	saved, hosts := info("hostname"), info("hosts")
	write("kernel", "bench-saved-source\n")
	run() // hibernate restored a different transient hostname
	run() // already converged
	if !os.SameFile(saved, info("hostname")) || !os.SameFile(hosts, info("hosts")) {
		t.Fatal("replaced a current identity file")
	}
}

type identityGuest struct {
	rt.NativeGuestControl
	ref     rt.ExecutionRef
	command []string
	exit    int
}

func (g *identityGuest) GuestExec(_ context.Context, ref rt.ExecutionRef, request rt.ExecRequest) (rt.ExecResult, error) {
	g.ref, g.command = ref, request.Command
	return rt.ExecResult{ExitCode: g.exit}, nil
}

func TestSyncGuestMachineIdentityScopesArguments(t *testing.T) {
	ref := rt.ExecutionRef{InstanceID: "vm", IncarnationID: "boot", ExecutionEpoch: 9}
	g := &identityGuest{}
	for _, name := range []string{"", "Dev $(touch /bad); X"} {
		want := ""
		if name != "" {
			want = "dev-touch-bad-x"
		}
		if err := SyncGuestMachineIdentity(t.Context(), g, ref, name); err != nil {
			t.Fatal(err)
		}
		if g.ref != ref || len(g.command) != 5 || !slices.Equal(g.command[:2], []string{"/bin/sh", "-ec"}) || g.command[4] != want || name != "" && strings.Contains(g.command[2], name) {
			t.Fatalf("unexpected Guest exec arguments: %q", g.command)
		}
	}
	g.exit = 1
	if err := SyncGuestMachineIdentity(t.Context(), g, ref, "box"); err == nil {
		t.Fatal("failed provisioning reported success")
	}
}

func TestGuestHostnameFieldsPreserveOldOperationDigests(t *testing.T) {
	legacyLaunch := `{"operation_id":"","request_digest":"","expected":{"instance_id":"","incarnation_id":null,"execution_epoch":0},"kind":"","parameters":{"name":"","boot_profile":"","cpus":0,"memory_mib":0,"disks":null,"init":"","args":null}}`
	legacyFork := `{"operation_id":"","request_digest":"","expected":{"instance_id":"","incarnation_id":"","execution_epoch":0},"kind":"","parameters":{"children":null}}`
	launch := rt.LaunchSubmission{}
	fork := rt.ForkSubmission{}
	fork.Parameters.ChildHostnames = []string{}
	l, f := launchDigest(launch), nativeForkDigest(fork)
	if l != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(legacyLaunch))) || f != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(legacyFork))) {
		t.Fatal("legacy launch or fork digest changed", l, f)
	}
	launch.Parameters.Hostname = "box"
	fork.Parameters.ChildHostnames = []string{"child"}
	if launchDigest(launch) == l || nativeForkDigest(fork) == f {
		t.Fatal("hostnames are missing from operation digests")
	}
}
