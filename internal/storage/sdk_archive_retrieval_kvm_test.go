package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Hold the first retrieval read so repeat restore requests are deterministic.
type sdkArchiveGate struct {
	mu      sync.Mutex
	path    string
	release chan struct{}
	reads   int
}

func (g *sdkArchiveGate) resume() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.release != nil {
		close(g.release)
		g.release = nil
	}
}

func startSDKArchiveGate(t *testing.T, provider *Provider) string {
	t.Helper()
	backend := provider.backend.(*s3Backend)
	proxy := httputil.NewSingleHostReverseProxy(&backend.endpoint)
	proxy.Transport = backend.client.Transport
	var gate sdkArchiveGate
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/_fixture/arm":
			closure := r.URL.Query().Get("digest")
			if !validDigest(closure) {
				http.Error(w, "invalid fixture closure", http.StatusBadRequest)
				return
			}
			gate.mu.Lock()
			defer gate.mu.Unlock()
			if gate.path != "" {
				http.Error(w, "retrieval already armed", http.StatusConflict)
				return
			}
			gate.path, gate.release = testScope+manifestKey(closure), make(chan struct{})
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/_fixture/resume":
			gate.resume()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/_fixture/state":
			gate.mu.Lock()
			reads := gate.reads
			gate.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]int{"manifest_reads": reads})
		default:
			gate.mu.Lock()
			var release <-chan struct{}
			if r.Method == http.MethodGet && r.URL.Path == gate.path {
				gate.reads++
				release = gate.release
			}
			gate.mu.Unlock()
			if release != nil {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(func() {
		gate.resume()
		server.Close()
	})
	return server.URL
}

func TestSDKArchiveReadGateReusesExistingSilo(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	provider, _ := startSilo(t)
	body := []byte("fixture manifest")
	closure := digest(body)
	key := manifestKey(closure)
	if err := provider.backend.PutIfAbsent(ctx, key, bytes.NewReader(body), int64(len(body)), closure); err != nil {
		t.Fatal(err)
	}
	endpoint := startSDKArchiveGate(t, provider)
	control := func(method, path string, status int) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, endpoint+"/_fixture/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s %s returned %d", method, path, res.StatusCode)
		}
		var state struct {
			Reads int `json:"manifest_reads"`
		}
		if status == http.StatusOK {
			if err := json.NewDecoder(res.Body).Decode(&state); err != nil {
				t.Fatal(err)
			}
		}
		return state.Reads
	}
	control(http.MethodPost, "arm?digest="+url.QueryEscape(closure), http.StatusNoContent)
	backend := *provider.backend.(*s3Backend)
	target, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	backend.endpoint = *target
	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		reader, _, err := backend.Open(ctx, key)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer reader.Close()
		payload, err := io.ReadAll(reader)
		done <- result{payload, err}
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for control(http.MethodGet, "state", http.StatusOK) == 0 {
		select {
		case result := <-done:
			t.Fatalf("initial read did not reach the gate: %v", result.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
	}
	select {
	case result := <-done:
		t.Fatalf("read finished while gated: %v", result.err)
	default:
	}
	control(http.MethodPost, "resume", http.StatusNoContent)
	select {
	case result := <-done:
		if result.err != nil || !bytes.Equal(result.body, body) {
			t.Fatalf("released read returned %q: %v", result.body, result.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if reads := control(http.MethodGet, "state", http.StatusOK); reads != 1 {
		t.Fatalf("read the selected Silo manifest %d times", reads)
	}
}

func TestSDKSnapshotRestoreFromArchiveKVM(t *testing.T) {
	repo := os.Getenv("SDK_ARCHIVE_KVM_REPO")
	if repo == "" {
		t.Skip("requires the isolated KVM fixture and explicit artifact paths")
	}
	if os.Geteuid() != 0 {
		t.Fatal("KVM fixture requires root")
	}
	for _, ns := range []string{"mnt", "net"} {
		current, err := os.Readlink("/proc/self/ns/" + ns)
		initial, initialErr := os.Readlink("/proc/1/ns/" + ns)
		if err != nil || initialErr != nil || current == initial {
			t.Fatalf("KVM fixture requires a private %s namespace: %v, %v", ns, err, initialErr)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	if output, err := exec.CommandContext(ctx, "ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		t.Fatalf("enable fixture loopback: %s: %v", output, err)
	}
	provider, _ := startSilo(t)
	endpoint := startSDKArchiveGate(t, provider)
	arguments := []string{"-B", filepath.Join(repo, "tests", "integration", "sdk_archive_retrieval_kvm.py"), "--silo", endpoint}
	for _, option := range []struct{ flag, env string }{
		{"--platformd", "SDK_ARCHIVE_KVM_PLATFORMD"},
		{"--sandboxctl", "SDK_ARCHIVE_KVM_SANDBOXCTL"},
		{"--runtime-archive", "SDK_ARCHIVE_KVM_RUNTIME"},
		{"--image", "SDK_ARCHIVE_KVM_IMAGE"},
	} {
		path := os.Getenv(option.env)
		if path == "" {
			t.Fatalf("missing %s", option.env)
		}
		arguments = append(arguments, option.flag, path)
	}
	command := exec.CommandContext(ctx, "python3", arguments...)
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		t.Fatal(err)
	}
}
