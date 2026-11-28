package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	rexRelease        = "0.1.0-preview.23"
	rexCommit         = "c67cc2d0c88ecc86f5d751079b809dd9e9047636"
	rexRevision       = 19
	rexServerEnv      = "SANDBOX_AGENT_REX_SERVER"
	rexTerminalFlavor = "com.superlogical.terminal.shell"
)

type rexClient struct {
	binary string
	server string
}

func defaultRex() rexClient { return rexClient{binary: "rex", server: os.Getenv(rexServerEnv)} }

func (r rexClient) run(ctx context.Context, input any, out any, args ...string) error {
	flags := []string{"--autostart=false"}
	if r.server != "" {
		path, ok := strings.CutPrefix(r.server, "unix://")
		if !ok || !filepath.IsAbs(path) {
			return errors.New("Rex endpoint must be an absolute Unix socket")
		}
		flags = append(flags, "--server", r.server)
	}
	if input != nil {
		args = append(args, "-")
	}
	cmd := exec.CommandContext(ctx, r.binary, append(flags, args...)...)
	cmd.Stderr = io.Discard
	if input != nil {
		body, err := json.Marshal(input)
		if err != nil {
			return err
		}
		cmd.Stdin = strings.NewReader(string(body))
	}
	raw, err := cmd.Output()
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func (r *rexClient) probe(ctx context.Context) (RexVersion, error) {
	var version RexVersion
	withVersion := exec.CommandContext(ctx, r.binary, "version")
	local, err := withVersion.Output()
	if err != nil {
		return version, errors.New("Rex client is unavailable")
	}
	lines := strings.Split(string(local), "\n")
	if len(lines) < 4 || lines[0] != "rex "+rexRelease || lines[1] != "commit: "+rexCommit ||
		!strings.HasPrefix(lines[3], "api: revision 19 ") {
		return version, errors.New("Rex client release identity mismatch")
	}
	if err := r.resolveLocalServer(ctx); err != nil {
		return version, err
	}
	if err := r.run(ctx, nil, &version, "api", "call", "server.version"); err != nil ||
		version.Version != rexRelease || version.Commit != rexCommit || version.APIRevision != rexRevision || version.Dirty {
		return version, errors.New("Rex server release identity mismatch")
	}
	var api struct {
		Methods []struct {
			Name string `json:"name"`
		} `json:"methods"`
	}
	if err := r.run(ctx, nil, &api, "api", "list", "--json"); err != nil {
		return version, errors.New("Rex method catalog is unavailable")
	}
	methods := map[string]bool{}
	for _, m := range api.Methods {
		methods[m.Name] = true
	}
	for _, required := range []string{"session.create", "session.list", "session.view", "session.attach", "session.detach"} {
		if !methods[required] {
			return version, errors.New("Rex method catalog lacks managed terminal support")
		}
	}
	return version, nil
}

func (r *rexClient) resolveLocalServer(ctx context.Context) error {
	local := func(client rexClient) bool {
		var status struct {
			Endpoint string `json:"endpoint"`
		}
		if err := client.run(ctx, nil, &status, "server", "status", "--json"); err != nil {
			return false
		}
		return strings.HasPrefix(status.Endpoint, "unix:///")
	}
	if local(*r) {
		return nil
	}
	if r.server != "" {
		return errors.New("configured Rex Unix socket is unavailable")
	}
	uid := os.Geteuid()
	stateHome := os.Getenv("XDG_STATE_HOME")
	home, _ := os.UserHomeDir()
	if stateHome == "" {
		stateHome = filepath.Join(home, ".local", "state")
	}
	runtimeDirs := []string{
		os.Getenv("REX_RUNTIME_DIR"),
		filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "rex"),
		filepath.Join("/run/user", strconv.Itoa(uid), "rex"),
		filepath.Join(stateHome, "rex", "run"),
	}
	for _, dir := range runtimeDirs {
		endpoint := rexRuntimeEndpoint(dir, uid)
		if endpoint == "" {
			continue
		}
		selected := *r
		selected.server = endpoint
		if local(selected) {
			r.server = endpoint
			return nil
		}
	}
	return errors.New("Rex is unavailable on a local Unix socket")
}

// The Task runner may omit XDG_RUNTIME_DIR from its process environment.
func rexRuntimeEndpoint(dir string, uid int) string {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return ""
	}
	socket := filepath.Join(dir, "server.sock")
	for _, path := range []string{dir, socket} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm()&0022 != 0 {
			return ""
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != uid {
			return ""
		}
		if (path == socket && info.Mode().Type() != os.ModeSocket) || (path != socket && !info.IsDir()) {
			return ""
		}
	}
	return "unix://" + socket
}

func (r rexClient) open(ctx context.Context, cfg Config) (sessionID, blockID string, err error) {
	if _, err = r.probe(ctx); err != nil {
		return "", "", err
	}
	key := sha256.Sum256([]byte(cfg.SessionID + "\x00" + cfg.OwnerEpoch))
	label := "sandbox-agent-" + hex.EncodeToString(key[:16])
	find := func() (string, string, error) {
		var list struct {
			Sessions []struct {
				ID    string `json:"session_id"`
				Label string `json:"label"`
			} `json:"sessions"`
		}
		if err := r.run(ctx, nil, &list, "api", "call", "session.list"); err != nil {
			return "", "", err
		}
		var found string
		for _, session := range list.Sessions {
			if session.Label == label {
				if found != "" {
					return "", "", errors.New("multiple Rex terminals match the session")
				}
				found = session.ID
			}
		}
		if found == "" {
			return "", "", nil
		}
		var view struct {
			Windows []struct {
				Layers []struct {
					Blocks []struct {
						ID     string `json:"block_id"`
						Flavor string `json:"flavor"`
						Label  string `json:"label"`
					} `json:"blocks"`
				} `json:"layers"`
			} `json:"windows"`
		}
		if err := r.run(ctx, map[string]string{"session_id": found}, &view, "api", "call", "session.view"); err != nil {
			return "", "", err
		}
		for _, window := range view.Windows {
			for _, layer := range window.Layers {
				for _, block := range layer.Blocks {
					if block.Flavor == rexTerminalFlavor && block.Label == "Agent Session" {
						return found, block.ID, nil
					}
				}
			}
		}
		return "", "", errors.New("managed Rex block is unavailable in the matching session")
	}
	if session, block, err := find(); session != "" || err != nil {
		return session, block, err
	}
	var created struct {
		ID      string `json:"session_id"`
		Windows []struct {
			Blocks []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	terminal := map[string]any{"flavor": rexTerminalFlavor, "label": "Agent Session", "options": map[string]any{
		"shell": "none", "command": []string{CommandPath, "terminal", cfg.SessionID}, "cwd": cfg.Cwd,
		"exit": map[string]bool{"on_completion": false},
	}}
	payload := map[string]any{"label": label, "initial_windows": []any{
		map[string]any{"window_label": "Agent Session", "layout": map[string]any{"block": terminal}},
	}}
	if err = r.run(ctx, payload, &created, "api", "call", "session.create"); err != nil {
		if s, b, e := find(); e == nil && s != "" {
			return s, b, nil
		}
		return "", "", errors.New("Rex terminal create outcome is unknown")
	}
	if created.ID == "" || len(created.Windows) != 1 || len(created.Windows[0].Blocks) != 1 {
		return "", "", errors.New("Rex terminal creation receipt is incomplete")
	}
	return created.ID, created.Windows[0].Blocks[0], nil
}
