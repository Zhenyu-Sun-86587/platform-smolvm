package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const m02ControlToken = "sandboxctl-m02-fixture-device-secret"

func m02Profile(t *testing.T, origin string) *client {
	t.Helper()
	c := &client{configDir: filepath.Join(t.TempDir(), "client"), profileName: "test"}
	dir, err := c.profileDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDirectory(dir); err != nil {
		t.Fatal(err)
	}
	profile := localProfile{Origin: origin, Token: m02ControlToken, deviceProfile: deviceProfile{DeviceID: "device_m02", CredentialID: "fixture-credential"}}
	raw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(filepath.Join(dir, "profile.json"), raw); err != nil {
		t.Fatal(err)
	}
	return c
}

func m02Command(t *testing.T, c *client, args ...string) (string, string, error) {
	t.Helper()
	t.Setenv("SANDBOX_TOKEN", "")
	t.Setenv("SANDBOX_URL", "")
	root, _ := rootCommand()
	var output, stderr bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&stderr)
	root.SetArgs(append([]string{"--config-dir", c.configDir, "--profile", c.profileName, "--json"}, args...))
	returnResult := root.Execute()
	return output.String(), stderr.String(), returnResult
}

func TestM02DaemonSSHEventAndReconnect(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen unavailable")
	}
	const creatorToken = "sandboxctl-m02-other-device"
	var revision atomic.Int32
	streams := make(chan chan string, 4)
	created := make(chan struct{}, 1)
	var linked atomic.Pointer[string]
	hostKey := fixtureSSHPublicKey(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+m02ControlToken && auth != "Bearer "+creatorToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/templates":
			fmt.Fprint(w, `{"items":[{"template_id":"system","spec":{"boot_mode":"system"}}]}`)
		case "/v1/runtime-profiles":
			fmt.Fprint(w, `{"items":[{"runtime_instance_id":"local","capabilities":{"boot.system":{"supported":true}}}]}`)
		case "/v1/control":
			fmt.Fprint(w, `{"control_epoch":"m02-test-epoch"}`)
		case "/v1/account/ssh-key":
			fixtureAliasKey(w, r, &linked)
		case "/v1/operations/op_m02/wait":
			fmt.Fprint(w, `{"kind":"create","operation_id":"op_m02","state":"succeeded","effect":"applied"}`)
		case "/v1/machines":
			if r.Method == http.MethodPost {
				if auth != "Bearer "+creatorToken {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				revision.Store(1)
				created <- struct{}{}
				w.WriteHeader(http.StatusAccepted)
				fmt.Fprint(w, `{"kind":"create","operation_id":"op_m02","state":"succeeded","effect":"applied"}`)
				return
			}
			fmt.Fprint(w, `{"items":[]}`)
		case "/v1/ssh-endpoints":
			var name string
			switch revision.Load() {
			case 0:
				name = "initial"
			case 1:
				name = "other-client"
			default:
				name = "after-disconnect"
			}
			fmt.Fprintf(w, `{"enabled":true,"device":true,"items":[{"machine_id":"m_m02","name":%q,"hostname":"initial.ssh.example","port":14217,"host_key":%q}]}`, name, hostKey)
		case "/v1/events":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, ": heartbeat\n\n")
			flusher := w.(http.Flusher)
			flusher.Flush()
			events := make(chan string, 2)
			select {
			case streams <- events:
			case <-r.Context().Done():
				return
			}
			for {
				select {
				case <-created:
					fmt.Fprint(w, "event: machine\ndata: {}\n\n")
					flusher.Flush()
				case event := <-events:
					if event == "" {
						return
					}
					fmt.Fprintf(w, "event: %s\ndata: {}\n\n", event)
					flusher.Flush()
				case <-r.Context().Done():
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := m02Profile(t, server.URL)
	sshConfig := filepath.Join(t.TempDir(), "ssh", "config")
	if err := os.Mkdir(filepath.Dir(sshConfig), 0o700); err != nil {
		t.Fatal(err)
	}
	const userConfig = "Host user-defined\n    HostName example.invalid\n"
	if err := os.WriteFile(sshConfig, []byte(userConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	generated, _, err := c.syncSSHAliases(ctx, true, sshConfig)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := os.ReadFile(sshConfig)
	if err != nil || !strings.HasSuffix(string(baseline), userConfig) {
		t.Fatalf("initial user config changed: %s, %v", baseline, err)
	}
	stopped, err := c.daemonObservedStatus(ctx)
	if err != nil || stopped.Running || !stopped.Saved || stopped.Origin != server.URL || stopped.LastSSHSync == nil {
		t.Fatalf("unexpected stopped status: %+v, %v", stopped, err)
	}
	done := make(chan error, 1)
	go func() { done <- c.runDaemon(ctx) }()
	defer cancel()
	var stream chan string
	select {
	case stream = <-streams:
	case <-ctx.Done():
		t.Fatalf("daemon did not subscribe: %v", ctx.Err())
	}
	check := func(host string) {
		t.Helper()
		for {
			raw, err := os.ReadFile(generated)
			if err == nil && strings.Contains(string(raw), "Host "+host+".pock\n") {
				return
			}
			if !daemonDelay(ctx, 35*time.Millisecond) {
				t.Fatalf("missing expected alias %s: %s", host, raw)
			}
		}
	}
	other := &client{configDir: t.TempDir(), profileName: "creator"}
	out, _, err := m02Command(t, other, "--token", creatorToken, "--url", server.URL,
		"machines", "create", "other-client", "--template", "system")
	if err != nil || !strings.Contains(out, "op_m02") {
		t.Fatalf("the second client's create was not accepted: %v %s", err, out)
	}
	check("other-client")
	t.Log("a second CLI's machine creation refreshed the subscribing profile")
	revision.Store(2)
	stream <- ""
	select {
	case <-streams:
	case <-ctx.Done():
		t.Fatalf("daemon did not reconnect: %v", ctx.Err())
	}
	check("after-disconnect")
	status, err := c.daemonStop(ctx)
	if err != nil || status.Running || !status.Saved {
		t.Fatalf("unexpected stopped status: %+v, %v", status, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("unexpected daemon exit: %v", err)
	}
	check("after-disconnect")
	preserved, err := os.ReadFile(sshConfig)
	if err != nil || !bytes.Equal(preserved, baseline) {
		t.Fatalf("daemon changed user config: %s, %v", preserved, err)
	}
	raw, err := json.Marshal(status)
	if err != nil || bytes.Contains(raw, []byte(m02ControlToken)) {
		t.Fatalf("exposed credential in status: %s, %v", raw, err)
	}
}

func TestM02LocalBridgeExplicitSharesReplayAndPNG(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	c := m02Profile(t, "http://127.0.0.1:8443")
	file := filepath.Join(home, "approved")
	if err := os.WriteFile(file, []byte("a\nb\nc"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("restrict"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m02Command(t, c, "local", "share", "add", "selected", file); err == nil {
		t.Fatal("file sharing should require explicit opt-in")
	}
	if _, _, err := m02Command(t, c, "daemon", "settings", "--ssh-sync=false", "--bridge=true"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m02Command(t, c, "local", "share", "add", "outside", filepath.Join(home, "link")); err == nil {
		t.Fatal("symlink escaped the home boundary")
	}
	if _, _, err := m02Command(t, c, "local", "share", "add", "selected", file); err != nil {
		t.Fatal(err)
	}
	settings, err := c.readDaemonSettings()
	if err != nil || settings.SSHSync || !settings.Bridge {
		t.Fatalf("independent flags: %+v, %v", settings, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	delivery := bridgeDelivery{bridgeRequest: bridgeRequest{ID: "br_" + strings.Repeat("a", 32), Type: bridgeFileRead, Share: "selected", Tail: 2, ExpiresAt: time.Now().Add(time.Minute)}, DeviceID: "device_m02", Source: "device_remote"}
	result, fd := c.stageLocalBridge(ctx, delivery, settings)
	if fd == nil {
		t.Fatalf("failed to stage: %+v", result)
	}
	raw, err := io.ReadAll(io.NewSectionReader(fd, 0, 100))
	fd.Close()
	if err != nil || result.Error != "" || string(raw) != "b\nc" {
		t.Fatalf("invalid file result %q, %+v, %v", raw, result, err)
	}
	if result, replayFD := c.stageLocalBridge(ctx, delivery, settings); result.Error == "" || replayFD != nil {
		if replayFD != nil {
			replayFD.Close()
		}
		t.Fatalf("replay was executed: %+v", result)
	}
	delivery.Share = "unknown"
	var content bytes.Buffer
	if _, code := c.captureBridgeResult(ctx, delivery, settings, &content); code != "BRIDGE_SHARE_NOT_FOUND" || content.Len() != 0 {
		t.Fatalf("unknown file was accessible: %s, %q", code, &content)
	}
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	content.Reset()
	if err := png.Encode(&content, img); err != nil {
		t.Fatal(err)
	}
	expected := bytes.Clone(content.Bytes())
	imagePath := filepath.Join(home, "clipboard.png")
	if err := os.WriteFile(imagePath, expected, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m02Command(t, c, "local", "clipboard", "publish", "--", imagePath); err != nil {
		t.Fatal(err)
	}
	delivery.Type = bridgeClipboardPNG
	content.Reset()
	if contentType, code := c.captureBridgeResult(ctx, delivery, settings, &content); code != "" || contentType != "image/png" || !bytes.Equal(content.Bytes(), expected) {
		t.Fatalf("invalid PNG result: %q, %q", contentType, code)
	}

	// Even an identically numbered device cannot inherit authorization
	// after the user replaces the local profile with another origin.
	profile, err := c.readProfile()
	if err != nil {
		t.Fatal(err)
	}
	profile.Origin = "http://127.0.0.1:9443"
	dir, _ := c.profileDirectory()
	raw, err = json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(filepath.Join(dir, "profile.json"), raw); err != nil {
		t.Fatal(err)
	}
	if status, err := c.daemonObservedStatus(ctx); err != nil || status.Bridge {
		t.Fatalf("bridge authorization leaked across origins: %+v, %v", status, err)
	}
	if _, _, err := m02Command(t, c, "daemon", "settings", "--bridge=true"); err != nil {
		t.Fatal(err)
	}
	settings, err = c.readDaemonSettings()
	if err != nil || len(settings.Shares) != 0 {
		t.Fatalf("shares leaked across origins: %+v, %v", settings, err)
	}
	if _, err := c.readBridgeClipboard(profile.Origin, profile.DeviceID); err == nil {
		t.Fatal("clipboard leaked across origins")
	}
}

func TestM02BridgeCallerRetriesSameTargetAndRequest(t *testing.T) {
	var mu sync.Mutex
	var requests []bridgeRequest
	var rejectedRedirect, resultGets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/redirect-target":
			rejectedRedirect.Add(1)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/local-bridge/requests":
			var request bridgeRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			requests = append(requests, request)
			attempt := len(requests)
			mu.Unlock()
			if attempt == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(bridgeDelivery{bridgeRequest: request, DeviceID: "device_selected"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/local-bridge/requests/"):
			if resultGets.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := m02Profile(t, server.URL)
	_, _, err := m02Command(t, c, "local", "read", "approved", "--device", "selected")
	var failure *apiError
	if !errors.As(err, &failure) || failure.Status != http.StatusTemporaryRedirect || rejectedRedirect.Load() != 0 || resultGets.Load() != 2 {
		t.Fatalf("unexpected redirect handling: %v, %d", err, rejectedRedirect.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 || requests[0] != requests[1] || requests[0].Device != "selected" || !bridgeRequestID.MatchString(requests[0].ID) {
		t.Fatalf("request identity or target changed on retry: %+v", requests)
	}
}

func releaseArtifact(version string) []byte {
	return []byte("#!/bin/sh\ncase \"$1\" in\ncompletion) echo '# completion " + version + "' ;;\nclient) echo 'pock machines " + version + "' ;;\n*) exit 1 ;;\nesac\n")
}

func TestM02ClientUpdatePreservesOptions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/bash")
	c := m02Profile(t, "http://127.0.0.1:8443")
	source := filepath.Join(t.TempDir(), "artifact")
	if err := os.WriteFile(source, releaseArtifact("initial"), 0o700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(home, ".local", "bin", "pock")
	skill := filepath.Join(c.configDir, "skills", "sandboxctl", "SKILL.md")
	args := []string{"client", "install", "--binary", source, "--path", "--completions", "--skills"}
	if _, _, err := m02Command(t, c, args...); err != nil {
		t.Fatal(err)
	}
	update := releaseArtifact("updated")
	if err := os.WriteFile(source, update, 0o700); err != nil {
		t.Fatal(err)
	}
	result, _, err := m02Command(t, c, "client", "update", "--binary", source)
	if err != nil {
		t.Fatal(err)
	}
	var choices clientInstallChoices
	if err := json.Unmarshal([]byte(result), &choices); err != nil || !choices.Path || !choices.Completions || !choices.Skills || choices.Daemon || choices.Bridge {
		t.Fatalf("update lost selections: %s, %v", result, err)
	}
	if raw, err := os.ReadFile(binary); err != nil || !bytes.Equal(raw, update) {
		t.Fatalf("updated binary differs: %s, %v", raw, err)
	}
	if raw, err := os.ReadFile(skill); err != nil || !bytes.Contains(raw, []byte("pock machines updated")) {
		t.Fatalf("missing current skill: %s, %v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(home, ".bashrc")); err != nil || bytes.Count(raw, []byte("# sandboxctl client integration")) != 1 {
		t.Fatalf("rc integration was duplicated: %s, %v", raw, err)
	}
}
