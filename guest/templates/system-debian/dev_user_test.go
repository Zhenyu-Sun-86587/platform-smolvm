package systemdebian

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureDevUserPreparedImage(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"bin", "etc/sudoers.d", "home/dev/workspace"} {
		if err := os.MkdirAll(filepath.Join(root, path), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(file, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, file), []byte(data), 0755); err != nil {
			t.Fatal(err)
		}
	}
	const policy = "dev ALL=(ALL) NOPASSWD:ALL\n"
	const rule = "etc/sudoers.d/90-sandbox-dev"
	write(rule, policy)
	// The host need not have a dev account or be able to chown files to 1002.
	// Only these two read-only utilities are available on the fast path.
	write("bin/id", "#!/bin/sh\n[ \"$*\" = dev ] && echo \"$ACCOUNT\"\n")
	write("bin/stat", `#!/bin/sh
[ "$1" = -c ] && [ "$2" = '%u:%g:%a' ] && [ "$3" = "./home/dev" ] &&
    [ "$4" = "./home/dev/workspace" ] && [ "$5" = "./etc/sudoers.d/90-sandbox-dev" ] || exit 1
printf '%s\n' 1002:1002:750 1002:1002:755 "0:0:$MODE"
`)
	script := strings.NewReplacer("/usr/sbin:/usr/bin:/sbin:/bin", "./bin",
		"/etc/sudoers.d", "./etc/sudoers.d", "/home/dev", "./home/dev").Replace(EnsureDevUser)
	const account = "uid=1002(dev) gid=1002(dev) groups=1002(dev),27(sudo)"
	for _, tc := range []struct{ account, mode, rule string }{
		{account, "440", policy}, {strings.Replace(account, "uid=1002", "uid=0", 1), "440", policy},
		{strings.TrimSuffix(account, ",27(sudo)"), "440", policy}, {account, "660", policy},
		{account, "440", policy + "extra\n"},
	} {
		write(rule, tc.rule)
		cmd := exec.Command("/bin/sh", "-ec", script, "ensure-dev", "--check")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "ACCOUNT="+tc.account, "MODE="+tc.mode)
		out, err := cmd.CombinedOutput()
		want := tc.account == account && tc.mode == "440" && tc.rule == policy
		if (err == nil) != want {
			t.Errorf("check %+v: %v %s", tc, err, out)
		}
	}
}
