package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNonTTYParity(t *testing.T) {
	tmp := t.TempDir()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	var b bytes.Buffer
	for _, args := range [][]string{{"all-in-one", "--dry-run", "--yes", "--owner-password", "FixtureSecret123"}, {"--dry-run", "--yes", "all-in-one"}, {}} {
		path := filepath.Join(tmp, "out")
		out, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		err = run(context.Background(), append(args, "--install-dir", tmp+"/install", "--data-dir", tmp+"/data", "--etc-dir", tmp+"/etc", "--run-dir", tmp+"/run", "--lang", "en"), in, out)
		out.Close()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(path)
		b.Reset()
		b.Write(data)
		if strings.ContainsAny(b.String(), "\x1b\r") || strings.Contains(b.String(), "FixtureSecret") || !strings.Contains(b.String(), "Preview complete.") {
			t.Fatalf("%s", data)
		}
	}
	names, _ := os.ReadDir(tmp)
	if len(names) != 1 {
		t.Fatal("dry run wrote installation files")
	}
}
func TestFlags(t *testing.T) {
	t.Setenv("DEEPFORK_TRUSTED_KSM", "1")
	o, _, e := parse([]string{"--yes", "worker-node", "--enable-hugepage-2mb", "--disable-trusted-ksm", "--warm-pool-cpu", "4"}, io.Discard)
	if e != nil || !o.Yes || !o.Huge || o.KSM || o.WarmCPU != 4 {
		t.Fatal(o, e)
	}
	t.Setenv("DEEPFORK_TRUSTED_KSM", "invalid")
	if _, _, e = parse(nil, io.Discard); e == nil {
		t.Fatal("invalid env")
	}
}
func TestUninstallPurgeDefault(t *testing.T) {
	o, _, e := parse([]string{"uninstall"}, io.Discard)
	if e != nil || !o.Purge {
		t.Fatalf("uninstall should purge data by default: purge=%v err=%v", o.Purge, e)
	}
	o, _, e = parse([]string{"uninstall", "--keep-data"}, io.Discard)
	if e != nil || o.Purge {
		t.Fatalf("--keep-data should preserve data: purge=%v err=%v", o.Purge, e)
	}
	o, _, e = parse([]string{"uninstall", "--keep-data", "--purge"}, io.Discard)
	if e != nil || !o.Purge {
		t.Fatalf("--purge should enable purge: purge=%v err=%v", o.Purge, e)
	}
}
