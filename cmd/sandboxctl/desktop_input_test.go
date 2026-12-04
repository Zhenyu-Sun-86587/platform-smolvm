package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPlanCLIDesktopScreenshotInputReleaseAndDenied(t *testing.T) {
	t.Setenv("SANDBOXCTL_CONFIG_DIR", t.TempDir())
	var pngFile bytes.Buffer
	if err := png.Encode(&pngFile, image.NewRGBA(image.Rect(0, 0, 8, 4))); err != nil {
		t.Fatal(err)
	}
	var submitted atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing platform credential")
		}
		if strings.HasPrefix(r.URL.Path, "/v1/machines/m_denied/computer/") {
			if r.URL.Path != "/v1/machines/m_denied/computer/display" && r.URL.Path != "/v1/machines/m_denied/computer/screenshot" {
				t.Errorf("a denied desktop received input: %s", r.URL.Path)
			}
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":"FORBIDDEN","message":"permission denied"}}`)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/control":
			fmt.Fprint(w, `{"control_epoch":"epoch"}`)
		case "POST /v1/machines/m_test/computer/screenshot":
			var input map[string]string
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["format"] != "png" {
				t.Errorf("wrong screenshot options: %v, %v", input, err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": pngFile.Bytes(), "format": "png", "width": 8, "height": 4})
		case "GET /v1/machines/m_test/computer/display":
			fmt.Fprint(w, `{"binding_generation":4,"execution_epoch":7,"display_generation":9}`)
		case "POST /v1/machines/m_test/computer/actions":
			var input struct {
				desktopInputIdentity
				ID     string         `json:"action_id"`
				Action map[string]any `json:"action"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			if input.desktopInputIdentity != (desktopInputIdentity{4, 7, 9}) || len(input.ID) == 0 ||
				r.Header.Get("If-Control-Epoch") != "epoch" || input.ID != r.Header.Get("Idempotency-Key") {
				t.Errorf("missing the current display identity or action intent: %+v", input)
			}
			switch submitted.Add(1) {
			case 1:
				if input.Action["type"] != "click" || input.Action["x"] != float64(0) || input.Action["y"] != float64(3) ||
					input.Action["button"] != "right" || input.Action["count"] != float64(2) {
					t.Errorf("unexpected click: %+v", input.Action)
				}
			case 2:
				if input.Action["type"] != "type" || input.Action["text"] != "桌面\nready" {
					t.Errorf("unexpected text: %+v", input.Action)
				}
			case 3:
				if input.Action["type"] != "release" {
					t.Errorf("unexpected release: %+v", input.Action)
				}
			case 4:
				fmt.Fprintf(w, `{"action_id":%q,"status":"failed","error":{"code":"DISPLAY_GENERATION_CHANGED","message":"display changed"}}`, input.ID)
				return
			default:
				t.Error("unexpected extra desktop input")
			}
			fmt.Fprintf(w, `{"action_id":%q,"status":"completed"}`, input.ID)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})

	target := filepath.Join(t.TempDir(), "screen.png")
	out, stderr, code := runCLI(t, handler, []string{"desktop", "screenshot", "m_test", "-o", target}, nil)
	data, err := os.ReadFile(target)
	if code != 0 || !strings.Contains(out, "Saved 8x4") || err != nil || !bytes.Equal(data, pngFile.Bytes()) {
		t.Fatalf("screenshot file %x: %v, exit %d, %s %s", data, err, code, out, stderr)
	}
	out, stderr, code = runCLI(t, handler, []string{"desktop", "screenshot", "m_test"}, nil)
	if code != 0 || out != pngFile.String() {
		t.Fatalf("screenshot stdout %x: exit %d %s", out, code, stderr)
	}
	for _, args := range [][]string{
		{"click", "m_test", "0", "3", "--button", "right", "--count", "2"},
		{"type", "m_test", "-"},
		{"release", "m_test"},
	} {
		out, stderr, code = runCLI(t, handler, append([]string{"--json", "desktop"}, args...), strings.NewReader("桌面\nready"))
		if code != 0 || !strings.Contains(out, `"status":"completed"`) {
			t.Fatalf("%v: exit %d, %s %s", args, code, out, stderr)
		}
	}
	out, stderr, code = runCLI(t, handler, []string{"--json", "desktop", "release", "m_test"}, nil)
	if code != 1 || out != "" || !strings.Contains(stderr, "DISPLAY_GENERATION_CHANGED") {
		t.Fatalf("failed receipt: exit %d, %s %s", code, out, stderr)
	}
	for _, args := range [][]string{
		{"screenshot", "m_denied", "-o", filepath.Join(t.TempDir(), "denied.png")},
		{"click", "m_denied", "0", "0"},
		{"type", "m_denied", "text"},
		{"release", "m_denied"},
	} {
		out, stderr, code = runCLI(t, handler, append([]string{"--json", "desktop"}, args...), nil)
		if code != 1 || out != "" || !strings.Contains(stderr, "FORBIDDEN") {
			t.Fatalf("%v: exit %d, %s %s", args, code, out, stderr)
		}
		if args[0] == "screenshot" {
			if _, err := os.Stat(args[len(args)-1]); !os.IsNotExist(err) {
				t.Fatalf("denied screenshot left an output file: %v", err)
			}
		}
	}
	if got := submitted.Load(); got != 4 {
		t.Fatalf("submitted %d inputs, want 4", got)
	}
}
