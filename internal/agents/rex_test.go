package agents

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestRexRuntimeEndpointRequiresOwnedPrivateSocket(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "rex")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// Keep the kernel sockaddr short independently of the checkout path.
	listener, err := net.Listen("unix", fmt.Sprintf("/proc/self/fd/%d/server.sock", root.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(filepath.Join(dir, "server.sock"), 0600); err != nil {
		t.Fatal(err)
	}
	uid := os.Geteuid()
	if actual := rexRuntimeEndpoint(dir, uid); actual != "unix://"+filepath.Join(dir, "server.sock") {
		t.Fatalf("owned Unix Rex socket not recognized: %q", actual)
	}
	if actual := rexRuntimeEndpoint(dir, uid+1); actual != "" {
		t.Fatalf("foreign Unix Rex socket accepted: %q", actual)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if actual := rexRuntimeEndpoint(dir, uid); actual != "" {
		t.Fatalf("writable Rex runtime directory accepted: %q", actual)
	}
}
