package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"sandbox-platform/internal/handoff"
)

func TestHandoffAndHandbackIncrementalCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("POCK_CONFIG_DIR", "")

	localDir := filepath.Join(t.TempDir(), "my-app")
	remoteDir := filepath.Join(t.TempDir(), "remote-workspace", "my-app")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "hello.txt"), []byte("hello v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "shared.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var savedBaselineGZ []byte
	var applyCalls atomic.Int32
	var fetchCalls atomic.Int32

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/machines/m_box":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"machine_id": "m_box", "name": "box", "power_state": "running", "revision": 1, "binding_generation": 1,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/machines/m_box/handoff/plan":
			var req struct {
				RemotePath string   `json:"remote_path"`
				LocalName  string   `json:"local_name"`
				IncludeGit bool     `json:"include_git"`
				All        bool     `json:"all"`
				Excludes   []string `json:"excludes"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			expectedRemote := "/home/pock/workspace/my-app"
			if req.RemotePath != "" && req.RemotePath != expectedRemote {
				t.Errorf("unexpected remote_path %q", req.RemotePath)
			}
			snap, err := handoff.ScanWorkspace(context.Background(), remoteDir, handoff.ScanOptions{IncludeGit: req.IncludeGit, All: req.All, Excludes: req.Excludes})
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			snap.Root = expectedRemote
			var anc *handoff.TreeSnapshot
			if len(savedBaselineGZ) > 0 {
				gz, _ := gzip.NewReader(bytes.NewReader(savedBaselineGZ))
				var s handoff.TreeSnapshot
				if json.NewDecoder(gz).Decode(&s) == nil {
					anc = &s
				}
				gz.Close()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"machine_id":      "m_box",
				"workspace_home":  "/home/pock",
				"remote_path":     expectedRemote,
				"remote_snapshot": snap,
				"ancestor":        anc,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/machines/m_box/handoff/apply":
			applyCalls.Add(1)
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != r.Header.Get("X-Content-SHA256") {
				http.Error(w, "sha mismatch", 400)
				return
			}
			// Decode PHSF01 apply stream and apply into remoteDir using handoff.ApplyHandbackStream.
			if len(raw) < 8 {
				http.Error(w, "short stream", 400)
				return
			}
			gz, err := gzip.NewReader(bytes.NewReader(raw[8:]))
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			// Extract PLAN_JSON (first frame) and forward remaining frames as blob-only PHSF01 stream.
			var hdr [5]byte
			if _, err := io.ReadFull(gz, hdr[:]); err != nil || hdr[0] != 0x01 {
				http.Error(w, "missing plan frame", 400)
				return
			}
			plen := int(uint32(hdr[1])<<24 | uint32(hdr[2])<<16 | uint32(hdr[3])<<8 | uint32(hdr[4]))
			pbuf := make([]byte, plen)
			if _, err := io.ReadFull(gz, pbuf); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			var plan handoff.ApplyPlan
			if err := json.Unmarshal(pbuf, &plan); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			rest, err := io.ReadAll(gz)
			gz.Close()
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			var rewrapped bytes.Buffer
			rewrapped.Write(raw[:8])
			gw := gzip.NewWriter(&rewrapped)
			_, _ = gw.Write(rest)
			_ = gw.Close()
			receipt, err := handoff.ApplyHandbackStream(plan, remoteDir, &rewrapped)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"handoff_id":  "hoff_1",
				"machine_id":  "m_box",
				"remote_path": "/home/pock/workspace/my-app",
				"receipt":     receipt,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/machines/m_box/handoff/baseline":
			savedBaselineGZ, _ = io.ReadAll(r.Body)
			_ = json.NewEncoder(w).Encode(map[string]any{"saved": true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/machines/m_box/handback/fetch":
			fetchCalls.Add(1)
			var req struct {
				RemotePath string              `json:"remote_path"`
				Blobs      []handoff.FetchBlob `json:"blobs"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			// Encode requested blobs as PHSF01 stream without plan frame.
			var stream bytes.Buffer
			stream.Write([]byte{'P', 'H', 'S', 'F', '0', '1', 0x01, 0x00})
			gw := gzip.NewWriter(&stream)
			for _, b := range req.Blobs {
				data, err := os.ReadFile(filepath.Join(remoteDir, filepath.FromSlash(b.Path)))
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				part := data[b.Offset : b.Offset+b.Size]
				d := sha256.Sum256(part)
				frame := append(d[:], part...)
				var h [5]byte
				h[0] = 0x02
				n := uint32(len(frame))
				h[1], h[2], h[3], h[4] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)
				_, _ = gw.Write(h[:])
				_, _ = gw.Write(frame)
			}
			_, _ = gw.Write([]byte{0x04, 0, 0, 0, 0})
			_ = gw.Close()
			payload := stream.Bytes()
			digest := sha256.Sum256(payload)
			w.Header().Set("X-Content-SHA256", hex.EncodeToString(digest[:]))
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	})

	// 1. Initial handoff (non-flat ~/workspace/my-app, zero archive leftover, binding saved in ~/.pock/handoff/).
	out, stderr, code := runCLI(t, handler, []string{"--json", "handoff", "m_box", "--src", localDir}, nil)
	if code != 0 {
		t.Fatalf("initial handoff failed (%d): %s %s", code, out, stderr)
	}
	if applyCalls.Load() != 1 {
		t.Fatalf("expected 1 apply call, got %d", applyCalls.Load())
	}
	if got, err := os.ReadFile(filepath.Join(remoteDir, "hello.txt")); err != nil || string(got) != "hello v1\n" {
		t.Fatalf("remote hello.txt mismatch: %q %v", got, err)
	}
	// Verify state is stored under ~/.pock/handoff/state.json and zero archive files exist in localDir.
	if _, err := os.Stat(filepath.Join(home, ".pock", "handoff", "state.json")); err != nil {
		t.Fatalf("expected ~/.pock/handoff/state.json: %v", err)
	}
	for _, dir := range []string{localDir, remoteDir} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".tar.gz") || strings.HasPrefix(e.Name(), ".pock-stage-") {
				t.Fatalf("unexpected leftover archive/stage %s in %s", e.Name(), dir)
			}
		}
	}

	// 2. Second handoff omitting MACHINE -> already up to date, 0 extra uploads!
	out, stderr, code = runCLI(t, handler, []string{"--json", "handoff", "--src", localDir}, nil)
	if code != 0 || !strings.Contains(out, `"up_to_date":true`) {
		t.Fatalf("second handoff failed (%d): %s %s", code, out, stderr)
	}
	if applyCalls.Load() != 1 {
		t.Fatalf("expected 0 extra apply calls when unchanged, got %d", applyCalls.Load())
	}

	// 3. Edit remote file & add new remote file -> handback omitting MACHINE!
	if err := os.WriteFile(filepath.Join(remoteDir, "hello.txt"), []byte("hello from sandbox\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteDir, "result.md"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, stderr, code = runCLI(t, handler, []string{"--json", "handback", "--dest", localDir}, nil)
	if code != 0 {
		t.Fatalf("handback failed (%d): %s %s", code, out, stderr)
	}
	if fetchCalls.Load() != 1 {
		t.Fatalf("expected 1 fetch call, got %d", fetchCalls.Load())
	}
	if got, _ := os.ReadFile(filepath.Join(localDir, "hello.txt")); string(got) != "hello from sandbox\n" {
		t.Fatalf("local hello.txt not updated: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(localDir, "result.md")); string(got) != "done\n" {
		t.Fatalf("local result.md missing: %q", got)
	}

	// 4. Two-sided conflict protection on shared.txt!
	if err := os.WriteFile(filepath.Join(localDir, "shared.txt"), []byte("local edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteDir, "shared.txt"), []byte("remote edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, stderr, code = runCLI(t, handler, []string{"--json", "handback", "--dest", localDir}, nil)
	if code == 0 || !strings.Contains(out, `"status":"conflict"`) {
		t.Fatalf("expected conflict abort, got code=%d out=%s stderr=%s", code, out, stderr)
	}
	if got, _ := os.ReadFile(filepath.Join(localDir, "shared.txt")); string(got) != "local edit\n" {
		t.Fatalf("conflict should not overwrite local file, got %q", got)
	}
	// With --force, remote wins.
	out, stderr, code = runCLI(t, handler, []string{"--json", "handback", "--dest", localDir, "--force"}, nil)
	if code != 0 {
		t.Fatalf("forced handback failed (%d): %s %s", code, out, stderr)
	}
	if got, _ := os.ReadFile(filepath.Join(localDir, "shared.txt")); string(got) != "remote edit\n" {
		t.Fatalf("forced handback should apply remote edit, got %q", got)
	}
}

func TestHandoffExplicitErrorOnUnsupportedGuestAgent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("POCK_CONFIG_DIR", "")
	localDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/machines/m_old":
			_ = json.NewEncoder(w).Encode(map[string]any{"machine_id": "m_old", "name": "old", "power_state": "running"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/machines/m_old/handoff/plan":
			w.WriteHeader(http.StatusNotImplemented)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":        "CAPABILITY_UNSUPPORTED",
					"capability":  "system-workspace-handoff-v1",
					"reason_code": "GUEST_HANDOFF_SYNC_UNSUPPORTED",
					"message":     "This machine's Guest Agent does not support incremental workspace handoff.",
				},
			})
		default:
			http.NotFound(w, r)
		}
	})
	_, stderr, code := runCLI(t, handler, []string{"handoff", "m_old", "--src", localDir}, nil)
	if code == 0 || !strings.Contains(stderr, "GUEST_HANDOFF_SYNC_UNSUPPORTED") {
		t.Fatalf("expected explicit unsupported error, got code=%d stderr=%s", code, stderr)
	}
}
