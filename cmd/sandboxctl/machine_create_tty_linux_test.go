package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type ttyReply struct{ prompt, input string }

// Use the real stdin/stdout file descriptors and the terminal line discipline.
func runCreateTTY(t *testing.T, args []string, replies []ttyReply) string {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "SANDBOXCTL_MANAGED_SSH_TEST_PROCESS=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	slave.Close()
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	reader := bufio.NewReader(master)
	var transcript strings.Builder
	for _, reply := range replies {
		for !strings.HasSuffix(transcript.String(), reply.prompt) {
			b, err := reader.ReadByte()
			if err != nil {
				t.Fatalf("waiting for %q: %v\n%q", reply.prompt, err, transcript.String())
			}
			transcript.WriteByte(b)
		}
		if _, err := master.WriteString(reply.input); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := io.Copy(&transcript, reader); err != nil && !errors.Is(err, unix.EIO) {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("CLI exit: %v\n%q", err, transcript.String())
	}
	return strings.ReplaceAll(transcript.String(), "\r\n", "\n")
}

func TestInteractiveCreateTTY(t *testing.T) {
	t.Setenv("SANDBOX_PROFILE", "default")
	t.Setenv("TERM", "xterm-256color")
	const key = "test-intent"
	seed := sha256.Sum256([]byte(key))
	base, next := machineNamePair(seed, 0), machineNamePair(seed, 1)
	const done = `{"operation_id":"op_new","kind":"create","state":"succeeded","effect":"applied","machine_id":"m_new","unknown":9007199254740993}`
	for _, tc := range []struct {
		label, command, name, source string
		replies                      []ttyReply
		connect, occupied, installed bool
	}{
		{"accept name and decline shell", "new", base, "Debian · v6", []ttyReply{{"Name your machine [" + base + "]: ", "\n"}, {" now? [Y/n] ", "n\n"}}, false, false, false},
		{"unused pair and default shell", "machine new --template t_system", next, "Debian · v6", []ttyReply{{"Name your machine [" + next + "]: ", "\r"}, {" now? [Y/n] ", "\r"}}, true, true, false},
		{"custom name and yes", "create --template t_base", "my box", "Alpine", []ttyReply{{"]: ", "my box\r"}, {" now? [Y/n] ", "y\r"}}, true, false, false},
		{"installed alias", "machine create warm-dawn --no-connect --template t_system --boot-mode system --runtime-instance deep", "warm-dawn", "System template", nil, false, false, true},
		{"explicit connect", "new warm-dawn -c", "warm-dawn", "Debian · v6", nil, true, false, false},
		{"stopped", "new stopped --start=false", "stopped", "Debian · v6", nil, false, false, false},
		{"restore", "new restored --from-snapshot snap_base --no-connect", "restored", "snapshot snap_base", nil, false, false, false},
		{"no wait", "new quick --no-wait", "quick", "", nil, false, false, false},
		{"json on tty", "new --json", suggestedMachineName(key), "", nil, false, false, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "sandboxctl")
			t.Setenv("SANDBOXCTL_CONFIG_DIR", config)
			color := tc.label == "accept name and decline shell"
			t.Setenv("NO_COLOR", "1")
			if color {
				os.Unsetenv("NO_COLOR")
			}
			var linked atomic.Pointer[string]
			hostKey := fixtureSSHPublicKey(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/templates":
					fmt.Fprint(w, `{"items":[{"template_id":"t_system","name":"Debian","version":6,"spec":{"boot_mode":"system"}},{"template_id":"t_base","name":"Alpine"}]}`)
				case "GET /v1/system/settings":
					fmt.Fprint(w, `{"default_boot_mode":"system"}`)
				case "GET /v1/runtime-profiles":
					fmt.Fprint(w, `{"items":[{"runtime_instance_id":"deep","capabilities":{"boot.system":{"supported":true}}}]}`)
				case "GET /v1/ssh-endpoints":
					if tc.installed {
						fmt.Fprintf(w, `{"enabled":true,"device":true,"items":[{"machine_id":"m_new","name":"warm-dawn","hostname":"warm-dawn.ssh.example","port":14217,"host_key":%q}]}`, hostKey)
					} else {
						fmt.Fprint(w, `{"enabled":false,"items":[]}`)
					}
				case "GET /v1/account/ssh-key", "PUT /v1/account/ssh-key":
					fixtureAliasKey(w, r, &linked)
				case "GET /v1/machines":
					switch {
					case tc.installed:
						fmt.Fprint(w, `{"items":[{"machine_id":"m_new","name":"warm-dawn","boot_mode":"system","capabilities":{"access.managed_ssh":{"status":"supported","constraints":{"manage_allowed":true}}}}]}`)
					case tc.occupied:
						fmt.Fprintf(w, `{"items":[{"machine_id":"m_old","name":%q}]}`, base)
					case len(tc.replies) > 0 && r.URL.Query().Get("ref") == base:
						fmt.Fprint(w, `{"items":[]}`)
					default:
						t.Errorf("unexpected inventory %s", r.URL)
					}
				case "POST /v1/machines", "POST /v1/restores":
					var body struct{ Name string }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name != tc.name || r.Header.Get("Idempotency-Key") != key {
						t.Errorf("create name=%q key=%q err=%v", body.Name, r.Header.Get("Idempotency-Key"), err)
					}
					fmt.Fprint(w, `{"operation_id":"op_new","state":"queued"}`)
				case "GET /v1/operations/op_new/wait":
					if tc.label == "no wait" {
						t.Error("unexpected wait")
					}
					fmt.Fprint(w, done)
				case "GET /v1/control":
					fmt.Fprint(w, `{"control_epoch":"epoch"}`)
				case "GET /v1/machines/m_new":
					fmt.Fprint(w, `{"machine_id":"m_new","power_state":"running","guest_management_status":"ready","resources":{"cpu_count":1,"memory_mib":512},"capabilities":{"access.managed_ssh":{"status":"supported","constraints":{"manage_allowed":true}}}}`)
				case "GET /v1/machines/m_new/ssh-tunnel":
					serveCreateTerminal(t, w, r, "shell m_new\n", 0, false)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			if tc.installed {
				c := &client{configDir: config, profileName: "default"}
				profile, err := c.profileDirectory()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(profile, 0700); err != nil {
					t.Fatal(err)
				}
				if err := writePrivateJSON(filepath.Join(profile, "profile.json"), localProfile{Origin: server.URL, Token: "fixture"}); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(config, "ssh-config")
				if err := os.WriteFile(target, []byte(sshInclude(filepath.Join(config, "managed-ssh.conf"))), 0600); err != nil {
					t.Fatal(err)
				}
				if err := writePrivateJSON(filepath.Join(config, "installed-ssh.json"), installedSSH{Profile: "default", Target: target, OriginPin: managedSSHOriginPin(server.URL)}); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"--url", server.URL + "/", "--token", "fixture", "--control-epoch", "epoch", "--idempotency-key", key}
			args = append(args, strings.Fields(tc.command)...)
			out := runCreateTTY(t, args, tc.replies)
			switch tc.label {
			case "json on tty":
				if out != done+"\n" {
					t.Fatalf("JSON %q", out)
				}
				return
			case "no wait":
				if out != "Create quick: request accepted\n" {
					t.Fatalf("receipt %q", out)
				}
				return
			}
			size := "1 vCPU · 0.5 GiB"
			name := tc.name
			if color {
				name = "\x1b[35m" + name + "\x1b[0m"
			}
			ssh := ""
			if tc.installed {
				ssh = "  ssh      ssh warm-dawn.pock\n"
			}
			want := fmt.Sprintf("    name: %s\n      id: m_new\n    size: %s\n  source: %s\n    boot: ", name, size, tc.source)
			links := "ms\n\nConnect:\n" + ssh + "  cli      " + connectCommand(tc.name, "m_new") + "\n  browser  " + server.URL + "/#/machines/m_new\n"
			if !regexp.MustCompile(regexp.QuoteMeta(want)+`[0-9]+`+regexp.QuoteMeta(links)).MatchString(out) ||
				strings.Contains(out, "Creating ") || strings.Contains(out, "shell m_new") != tc.connect ||
				strings.Contains(out, "Connect to "+tc.name+" now? [Y/n] ") != (len(tc.replies) > 1) {
				t.Fatalf("unexpected transcript %q", out)
			}
		})
	}
}
