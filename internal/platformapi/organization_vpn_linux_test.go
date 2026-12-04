package platformapi

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestVPNListenerSharesWildcardManagementPort(t *testing.T) {
	wildcard, err := ListenManagement(t.Context(), "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wildcard.Close()
	_, port, err := net.SplitHostPort(wildcard.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	private, err := ingressTCPListener(t.Context(), "127.0.0.1:"+port, "lo")
	if err != nil {
		t.Fatal(err)
	}
	defer private.Close()
	for listener, marker := range map[net.Listener]string{private: "private", wildcard: "wildcard"} {
		go func() {
			conn, err := listener.Accept()
			if err == nil {
				defer conn.Close()
				_, _ = io.WriteString(conn, marker)
			}
		}()
	}
	for address, want := range map[string]string{"127.0.0.1": "private", "127.0.0.2": "wildcard"} {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(address, port), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		received, err := io.ReadAll(conn)
		_ = conn.Close()
		if err != nil || string(received) != want {
			t.Fatalf("connection to %s reached %q, wanted %q: %v", address, received, want, err)
		}
	}
}

func TestOrganizationVPNEnrollmentOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "enrollments.json")
	if err := os.WriteFile(path, []byte(`[
		{"organization_id":"primary","provider":"netbird","interface":"wt0","address":"100.80.0.1","management_url":"https://controller.example"}
	]`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_ORGANIZATION_VPN_ENROLLMENTS", path)
	original := organizationVPN{Provider: "netbird", Interface: "wt0", Address: "100.80.0.1", ManagementURL: "https://controller.example"}
	if !vpnEnrollmentMatches("primary", original) || vpnEnrollmentMatches("secondary", original) {
		t.Fatal("the same enrollment was not exclusive to the selected organization")
	}
	original.ManagementURL = "https://other.example"
	if vpnEnrollmentMatches("primary", original) {
		t.Fatal("changing the management URL bypassed enrollment approval")
	}
}
