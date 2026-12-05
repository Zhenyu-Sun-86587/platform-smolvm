package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestPlanCLIEnvPushAtomicModeAndBytes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("runs the Linux Guest shell script locally")
	}
	local := filepath.Join(t.TempDir(), ".env")
	directory := t.TempDir()
	target := filepath.Join(directory, ".env")
	for _, name := range []string{"first write", "overwrite 0644", "interrupted input"} {
		t.Run(name, func(t *testing.T) {
			data := []byte("FIXTURE_SECRET=ê\r\nB=two\x00\xff")
			if err := os.WriteFile(local, data, 0600); err != nil {
				t.Fatal(err)
			}
			var old os.FileInfo
			if name != "first write" {
				if err := os.WriteFile(target, []byte("previous"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0644); err != nil {
					t.Fatal(err)
				}
				var err error
				old, err = os.Stat(target)
				if err != nil {
					t.Fatal(err)
				}
			}
			commands := make(chan []string, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/machines/m_test":
					fmt.Fprint(w, `{"machine_id":"m_test","revision":2}`)
				case "GET /v1/control":
					fmt.Fprint(w, `{"control_epoch":"epoch"}`)
				case "POST /v1/machines/m_test/exec":
					var request struct {
						Argv        []string `json:"argv"`
						User        string   `json:"user"`
						Interactive bool     `json:"interactive"`
						TTY         bool     `json:"tty"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Interactive || request.TTY ||
						request.User != "root" || r.Header.Get("If-Match") != `"2"` ||
						strings.Contains(strings.Join(request.Argv, " "), "FIXTURE_SECRET") || len(request.Argv) < 5 ||
						!slices.Equal(request.Argv[:4], []string{"/usr/sbin/runuser", "-u", "pock", "--"}) {
						t.Errorf("unexpected execution request: %+v, %v", request, err)
						http.Error(w, "unexpected execution", 400)
						return
					}
					commands <- request.Argv[4:] // Run the Guest script as the local fixture account.
					fmt.Fprint(w, `{"exec_id":"exec_env"}`)
				case "GET /v1/execs/exec_env/attach":
					ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{terminalProtocol}})
					if err != nil {
						t.Error(err)
						return
					}
					defer ws.CloseNow()
					ctx := r.Context()
					if err := wsjson.Write(ctx, ws, terminalFrame{Type: "ready"}); err != nil {
						t.Error(err)
						return
					}
					var payload bytes.Buffer
					for {
						var frame terminalInput
						if err := wsjson.Read(ctx, ws, &frame); err != nil {
							t.Error(err)
							return
						}
						payload.Write(frame.Data)
						if frame.EOF {
							break
						}
					}
					if !bytes.Equal(payload.Bytes(), data) {
						t.Error("stdin did not carry the exact local bytes")
					}
					if name == "interrupted input" {
						payload.Truncate(3)
					}
					argv := <-commands
					proc := exec.CommandContext(ctx, argv[0], argv[1:]...)
					var stdout, stderr bytes.Buffer
					proc.Stdin, proc.Stdout, proc.Stderr = &payload, &stdout, &stderr
					exit := 0
					if err := proc.Run(); err != nil {
						var status *exec.ExitError
						if !errors.As(err, &status) {
							t.Error(err)
							return
						}
						exit = status.ExitCode()
					}
					if stdout.Len() > 0 {
						_ = ws.Write(ctx, websocket.MessageBinary, stdout.Bytes())
					}
					if stderr.Len() > 0 {
						_ = wsjson.Write(ctx, ws, terminalFrame{Type: "stderr", Data: stderr.Bytes()})
					}
					_ = wsjson.Write(ctx, ws, terminalFrame{Type: "exit", ExitCode: &exit})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			})
			out, stderr, code := runCLI(t, handler, []string{"--json", "env", "push", "m_test", "--file", local, "--dest", directory}, nil)
			info, err := os.Stat(target)
			if err != nil {
				t.Fatalf("published file missing: %v (CLI %d %s %s)", err, code, out, stderr)
			}
			content, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if name == "interrupted input" {
				if code != 1 || !strings.Contains(stderr, "did not match") || string(content) != "previous" ||
					info.Mode().Perm() != 0644 || !os.SameFile(old, info) {
					t.Fatalf("interrupted upload replaced the destination: exit %d, %s %s", code, out, stderr)
				}
			} else if code != 0 || !strings.Contains(out, `"mode":"0600"`) || info.Mode().Perm() != 0600 ||
				!bytes.Equal(content, data) || old != nil && os.SameFile(old, info) {
				t.Fatalf("upload did not atomically publish private exact bytes: exit %d, %s %s, mode %o", code, out, stderr, info.Mode().Perm())
			}
			if entries, err := os.ReadDir(directory); err != nil || len(entries) != 1 {
				t.Fatalf("staged file left behind: %v %v", entries, err)
			}
		})
	}
}
