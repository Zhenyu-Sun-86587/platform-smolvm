package customsmolvm

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	rt "sandbox-platform/internal/runtime"
)

func TestSystemBootEnvironmentDoesNotSendValuesToOldServe(t *testing.T) {
	dir := t.TempDir()
	unsigned := `{"contracts":{"state_reader_id":"reader"},"guest":{"boot_profiles":["system-debian-v1"]},"platform":"linux-x86_64","schema":"RuntimeBundle/1"}`
	bundle := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(unsigned)))
	manifest := filepath.Join(dir, "manifest.json")
	withDigest := `{"bundle_digest":"` + bundle + `",` + strings.TrimPrefix(unsigned, "{")
	if err := os.WriteFile(manifest, []byte(withDigest), 0600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.ContentLength != 0 {
			t.Errorf("old Serve received a mutation or request body")
		}
		switch r.URL.Path {
		case capabilitiesPath:
			_ = json.NewEncoder(w).Encode(Handshake{
				Schema: "runtime-ext/v1", RouteID: "deep", RuntimeInstanceID: "serve", BundleDigest: bundle,
				StateReaderID: "reader", RequiredFeatures: []string{},
				Protocols: map[string]int{"RuntimeBundle": 1, "WorkerResource": 1, "StatePoint": 1, "CaptureControl": 1, "GuestIdentity": 1, "NetworkAttachment": 1, "BlockAttachment": 1},
				Capabilities: map[string]rt.Capability{rt.SystemBootCapability: {
					Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: rt.SystemBootProfile,
				}},
			})
		case bootEnvironmentPath:
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request path %s", r.URL.Path)
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
	adapter, err := New(Route{InstanceID: "serve", Bundle: bundle, Reader: "reader", Socket: socket, Manifest: manifest})
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.SubmitLaunchEnvironment(context.Background(), rt.LaunchSubmission{
		OperationID: "operation", RequestDigest: bundle, Kind: rt.Launch,
		Expected: rt.LaunchBinding{InstanceID: "instance"}, Parameters: rt.LaunchParameters{Name: "fixture", BootProfile: rt.SystemBootProfile},
	}, rt.BootEnvironmentAttempt{}, "synthetic-nonce", map[string]string{"TOKEN": "synthetic secret"})
	var capability *rt.CapabilityError
	if !errors.As(err, &capability) || capability.Status.ReasonCode != "BOOT_ENVIRONMENT_TRANSPORT_REQUIRED" {
		t.Fatalf("got %v from old Serve", err)
	}
}
