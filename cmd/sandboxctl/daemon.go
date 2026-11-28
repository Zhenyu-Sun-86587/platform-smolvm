package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

const daemonIPCVersion = 1

type daemonSettings struct {
	SSHSync      bool              `json:"ssh_sync_enabled"`
	Bridge       bool              `json:"bridge_enabled"`
	BridgeDevice string            `json:"bridge_device_id,omitempty"`
	BridgeOrigin string            `json:"bridge_origin,omitempty"`
	Shares       map[string]string `json:"shares,omitempty"`
}

type daemonStatus struct {
	deviceProfile
	Version           int        `json:"ipc_version"`
	Profile           string     `json:"profile"`
	Saved             bool       `json:"saved"`
	Origin            string     `json:"origin,omitempty"`
	Running           bool       `json:"running"`
	SSHSync           bool       `json:"ssh_sync_enabled"`
	Bridge            bool       `json:"bridge_enabled"`
	Connected         bool       `json:"platform_connected"`
	BridgeConnected   bool       `json:"bridge_connected"`
	LastSSHSync       *time.Time `json:"last_ssh_sync_at,omitempty"`
	SSHAliasCount     *int       `json:"ssh_alias_count,omitempty"`
	SSHAliasConflicts []string   `json:"ssh_alias_conflicts,omitempty"`
	SSHErr            string     `json:"ssh_sync_error,omitempty"`
	PlatformErr       string     `json:"platform_error,omitempty"`
	BridgeErr         string     `json:"bridge_error,omitempty"`
}

func (c *client) readDaemonSettings() (daemonSettings, error) {
	settings := daemonSettings{SSHSync: true}
	dir, err := c.profileDirectory()
	if err != nil {
		return settings, err
	}
	raw, err := readPrivate(filepath.Join(dir, "daemon.json"), 64<<10)
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	if json.Unmarshal(raw, &settings) != nil {
		return settings, errors.New("invalid saved daemon settings")
	}
	return settings, nil
}

func (c *client) editDaemonSettings(ctx context.Context, edit func(*daemonSettings) error) error {
	dir, err := c.profileDirectory()
	if err != nil {
		return err
	}
	if err := ensurePrivateDirectory(dir); err != nil {
		return err
	}
	lock, err := sshFileLock(ctx, filepath.Join(dir, ".daemon-settings.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	settings, err := c.readDaemonSettings()
	if err != nil {
		return err
	}
	if err = edit(&settings); err != nil {
		return err
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(dir, "daemon.json"), raw)
}

func (c *client) daemonLocalStatus() (daemonStatus, localProfile, daemonSettings, error) {
	status := daemonStatus{Version: daemonIPCVersion, Profile: c.profileName}
	settings, err := c.readDaemonSettings()
	if err != nil {
		return status, localProfile{}, settings, err
	}
	profile, err := c.readProfile()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return status, profile, settings, err
	}
	status.Saved, status.Origin, status.deviceProfile = err == nil, profile.Origin, profile.deviceProfile
	status.SSHSync = settings.SSHSync
	if dir, dirErr := c.localDirectory(); dirErr == nil && status.Saved {
		marker, markerErr := readInstalledSSH(filepath.Join(dir, "installed-ssh.json"))
		if markerErr == nil && marker.Profile == c.profileName && marker.matchesOrigin(profile.Origin) {
			info, statErr := os.Lstat(filepath.Join(dir, "managed-ssh.conf"))
			if statErr == nil && info.Mode().IsRegular() {
				lastSync := info.ModTime().UTC()
				status.LastSSHSync = &lastSync
			}
		}
	}
	// Authorization belongs to the device that enabled it, including across
	// logout or a subsequent sign-in under the same local profile name.
	status.Bridge = settings.Bridge && profile.DeviceID != "" && settings.BridgeDevice == profile.DeviceID && settings.BridgeOrigin == profile.Origin
	return status, profile, settings, nil
}

func (c *client) daemonSocket(create bool) (string, error) {
	dir, err := c.profileDirectory()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "daemon.sock")
	if len(path) < 100 {
		return path, nil
	}
	// Darwin has a 104-byte sockaddr_un path. Keep long config paths usable in
	// a private, owner-only directory with a socket name tied to the profile.
	dirID := sha256.Sum256([]byte(dir))
	socketDir := fmt.Sprintf("/tmp/sandboxctl-%d", os.Geteuid())
	if create {
		if err := ensurePrivateDirectory(socketDir); err != nil {
			return "", err
		}
	}
	return filepath.Join(socketDir, fmt.Sprintf("%x.sock", dirID[:16])), nil
}

type daemonIPC struct {
	Version int    `json:"ipc_version"`
	Action  string `json:"action"`
}

var errDaemonStopped = errors.New("daemon is stopped")

func (c *client) daemonCall(ctx context.Context, action string) (daemonStatus, error) {
	path, err := c.daemonSocket(false)
	if err != nil {
		return daemonStatus{}, err
	}
	directory, err := os.Lstat(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return daemonStatus{}, errDaemonStopped
	}
	if err != nil {
		return daemonStatus{}, err
	}
	if !directory.IsDir() || directory.Mode().Perm()&0o077 != 0 || !ownsSSHConfig(directory) {
		return daemonStatus{}, errors.New("daemon socket directory must be private and owned by the current user")
	}
	socket, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return daemonStatus{}, errDaemonStopped
	}
	if err != nil {
		return daemonStatus{}, err
	}
	if socket.Mode().Type() != os.ModeSocket || socket.Mode().Perm()&0o077 != 0 || !ownsSSHConfig(socket) {
		return daemonStatus{}, errors.New("daemon socket must be private and owned by the current user")
	}
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return daemonStatus{}, errDaemonStopped
	}
	if err != nil {
		return daemonStatus{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if err := json.NewEncoder(conn).Encode(daemonIPC{daemonIPCVersion, action}); err != nil {
		return daemonStatus{}, err
	}
	var result daemonStatus
	if err := json.NewDecoder(io.LimitReader(conn, 16<<10)).Decode(&result); err != nil {
		return daemonStatus{}, err
	}
	if result.Version != daemonIPCVersion || result.Profile != c.profileName {
		return daemonStatus{}, errors.New("incompatible local daemon IPC")
	}
	return result, nil
}

func (c *client) daemonObservedStatus(ctx context.Context) (daemonStatus, error) {
	status, err := c.daemonCall(ctx, "status")
	if !errors.Is(err, errDaemonStopped) {
		return status, err
	}
	local, _, _, err := c.daemonLocalStatus()
	return local, err
}

func (c *client) daemonStop(ctx context.Context) (daemonStatus, error) {
	if _, err := c.daemonCall(ctx, "stop"); err != nil && !errors.Is(err, errDaemonStopped) {
		return daemonStatus{}, err
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		status, err := c.daemonObservedStatus(wait)
		if err == nil && !status.Running {
			return status, nil
		}
		// The listener can close between an accepted stop and the status
		// probe, before the Unix socket is unlinked.
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.EPIPE) {
			return status, err
		}
		select {
		case <-wait.Done():
			return daemonStatus{}, wait.Err()
		case <-tick.C:
		}
	}
}

func (c *client) daemonStart(ctx context.Context) (daemonStatus, error) {
	dir, err := c.profileDirectory()
	if err != nil {
		return daemonStatus{}, err
	}
	if err := ensurePrivateDirectory(dir); err != nil {
		return daemonStatus{}, err
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lock, err := sshFileLock(wait, filepath.Join(dir, ".daemon-start.lock"))
	if err != nil {
		return daemonStatus{}, err
	}
	defer lock.Close()
	status, err := c.daemonObservedStatus(wait)
	if err != nil || status.Running {
		return status, err
	}
	binary, err := os.Executable()
	if err != nil {
		return daemonStatus{}, err
	}
	base, err := c.localDirectory()
	if err != nil {
		return daemonStatus{}, err
	}
	process := exec.Command(binary, "--config-dir", base, "--profile", c.profileName, "daemon", "run")
	process.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	process.Env = localClientProcessEnv()
	if err := process.Start(); err != nil {
		return daemonStatus{}, err
	}
	exited := make(chan error, 1)
	go func() { exited <- process.Wait() }()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		status, err := c.daemonObservedStatus(wait)
		if err != nil || status.Running {
			return status, err
		}
		select {
		case err := <-exited:
			return daemonStatus{}, fmt.Errorf("daemon exited during startup: %v; try sandboxctl daemon run", err)
		case <-wait.Done():
			return daemonStatus{}, wait.Err()
		case <-tick.C:
		}
	}
}

func localClientProcessEnv() []string {
	env := make([]string, 0)
	for _, pair := range os.Environ() {
		name, _, _ := strings.Cut(pair, "=")
		switch name {
		case "SANDBOX_TOKEN", "SANDBOX_URL", "SANDBOX_CA_FILE":
			continue
		}
		env = append(env, pair)
	}
	return env
}

func (c *client) daemonCommand() *cobra.Command {
	command := &cobra.Command{Use: "daemon", Short: "Manage the per-user Platform daemon"}
	var sshSync, bridge bool
	settings := sub("settings", "Read or change independent daemon feature settings", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		sshChanged := cmd.Flags().Changed("ssh-sync")
		bridgeChanged := cmd.Flags().Changed("bridge")
		if sshChanged || bridgeChanged {
			err := c.editDaemonSettings(cmd.Context(), func(settings *daemonSettings) error {
				if sshChanged {
					settings.SSHSync = sshSync
				}
				if bridgeChanged {
					return c.setLocalBridge(settings, bridge)
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		status, err := c.daemonObservedStatus(cmd.Context())
		if err != nil {
			return err
		}
		return c.print(cmd, status)
	})
	settings.Flags().BoolVar(&sshSync, "ssh-sync", true, "Set background OpenSSH Include synchronization")
	settings.Flags().BoolVar(&bridge, "bridge", false, "Set owner-device local sharing")
	command.AddCommand(
		settings,
		sub("status", "Show profile and daemon status", cobra.NoArgs, c.daemonStatusCommand(c.daemonObservedStatus)),
		sub("start", "Start this profile's daemon in the background", cobra.NoArgs, c.daemonStatusCommand(c.daemonStart)),
		sub("stop", "Stop the background daemon", cobra.NoArgs, c.daemonStatusCommand(c.daemonStop)),
		sub("run", "Run this profile's daemon in the foreground", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.runDaemon(cmd.Context())
		}),
	)
	return command
}

func (c *client) daemonStatusCommand(action func(context.Context) (daemonStatus, error)) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		status, err := action(cmd.Context())
		if err != nil {
			return err
		}
		return c.print(cmd, status)
	}
}

type daemonRuntime struct {
	mu            sync.Mutex
	status        daemonStatus
	sshConnected  bool
	sshConnectErr string
}

func (d *daemonRuntime) update(change func(*daemonStatus)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change(&d.status)
	d.status.Connected = d.sshConnected || d.status.BridgeConnected
	d.status.PlatformErr = ""
	if !d.status.Connected {
		if d.status.SSHSync {
			d.status.PlatformErr = d.sshConnectErr
		}
		if d.status.PlatformErr == "" && d.status.Bridge {
			d.status.PlatformErr = d.status.BridgeErr
		}
	}
}

func (c *client) runDaemon(parent context.Context) error {
	dir, err := c.profileDirectory()
	if err != nil {
		return err
	}
	if err := ensurePrivateDirectory(dir); err != nil {
		return err
	}
	status, _, _, err := c.daemonLocalStatus()
	if err != nil {
		return err
	}
	lockCtx, unlock := context.WithTimeout(parent, time.Second)
	lock, err := sshFileLock(lockCtx, filepath.Join(dir, ".daemon-run.lock"))
	unlock()
	if err != nil {
		return fmt.Errorf("acquire local daemon lock: %w", err)
	}
	defer lock.Close()
	path, err := c.daemonSocket(true)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().Type() != os.ModeSocket || !ownsSSHConfig(info) {
			return errors.New("refusing to replace an unmanaged daemon socket")
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}

	ctx, stop := context.WithCancel(parent)
	defer stop()
	status.Running = true
	runtime := &daemonRuntime{status: status}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.superviseDaemon(ctx, runtime)
	}()
	defer func() {
		stop()
		<-done
	}()
	acceptDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
		case <-acceptDone:
		}
	}()
	defer close(acceptDone)
	for {
		conn, err := listener.AcceptUnix()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		// Requests contain only a small local message. A serial handler and
		// deadline bound how much work the local endpoint can accept.
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		var request daemonIPC
		if json.NewDecoder(io.LimitReader(conn, 2<<10)).Decode(&request) == nil && request.Version == daemonIPCVersion {
			if request.Action == "status" || request.Action == "stop" {
				runtime.mu.Lock()
				status := runtime.status
				runtime.mu.Unlock()
				if local, _, _, err := c.daemonLocalStatus(); err == nil {
					changeIdentity := status.Origin != local.Origin || status.CredentialID != local.CredentialID || status.Saved != local.Saved
					status.Saved, status.Origin, status.deviceProfile = local.Saved, local.Origin, local.deviceProfile
					status.SSHSync, status.Bridge = local.SSHSync, local.Bridge
					status.BridgeConnected = status.Bridge && status.BridgeConnected && !changeIdentity
					if changeIdentity || !status.SSHSync && !status.Bridge {
						status.Connected = false
						status.PlatformErr = ""
					}
				}
				_ = json.NewEncoder(conn).Encode(status)
				if request.Action == "stop" {
					_ = conn.Close()
					return nil
				}
			}
		}
		_ = conn.Close()
	}
}

type daemonWorker struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (worker *daemonWorker) start(parent context.Context, run func(context.Context)) {
	ctx, cancel := context.WithCancel(parent)
	worker.cancel, worker.done = cancel, make(chan struct{})
	done := worker.done
	go func() {
		defer close(done)
		run(ctx)
	}()
}

func (worker *daemonWorker) stop() {
	if worker.cancel != nil {
		worker.cancel()
		<-worker.done
		worker.cancel, worker.done = nil, nil
	}
}

func (c *client) superviseDaemon(ctx context.Context, runtime *daemonRuntime) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var previous localProfile
	var ssh, bridge daemonWorker
	defer ssh.stop()
	defer bridge.stop()
	for {
		local, profile, _, err := c.daemonLocalStatus()
		identityChanged := !reflect.DeepEqual(previous, profile)
		wantSSH := err == nil && profile.Token != "" && local.SSHSync
		wantBridge := err == nil && profile.Token != "" && local.Bridge
		if identityChanged || !wantSSH {
			ssh.stop()
		}
		if identityChanged || !wantBridge {
			bridge.stop()
		}
		runtime.update(func(current *daemonStatus) {
			if err != nil {
				runtime.sshConnected, runtime.sshConnectErr = false, "could not read local daemon settings"
				current.BridgeConnected, current.BridgeErr = false, "could not read local daemon settings"
				return
			}
			current.Saved, current.Origin, current.deviceProfile = local.Saved, local.Origin, local.deviceProfile
			current.SSHSync, current.Bridge = local.SSHSync, local.Bridge
			if identityChanged {
				current.LastSSHSync, current.SSHAliasCount = local.LastSSHSync, nil
				current.SSHAliasConflicts = nil
			}
			if identityChanged || !wantSSH {
				runtime.sshConnected, runtime.sshConnectErr = false, ""
				current.SSHErr = ""
			}
			if identityChanged || !wantBridge {
				current.BridgeConnected, current.BridgeErr = false, ""
			}
		})
		previous = profile
		if wantSSH && ssh.cancel == nil {
			ssh.start(ctx, func(work context.Context) { c.watchDaemonSSH(work, runtime, profile) })
		}
		if wantBridge && bridge.cancel == nil {
			bridge.start(ctx, func(work context.Context) { c.pollLocalBridge(work, runtime, profile) })
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (c *client) watchDaemonSSH(ctx context.Context, runtime *daemonRuntime, profile localProfile) {
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		api := &client{origin: profile.Origin, token: profile.Token, caFile: profile.CAFile}
		defer func() {
			if api.http != nil {
				api.http.CloseIdleConnections()
			}
		}()
		for ctx.Err() == nil {
			err := subscribeDaemonEvents(ctx, api, func(ready bool) {
				if ready {
					runtime.update(func(_ *daemonStatus) { runtime.sshConnected, runtime.sshConnectErr = true, "" })
				}
				notify()
			})
			if ctx.Err() == nil {
				runtime.update(func(_ *daemonStatus) {
					runtime.sshConnected, runtime.sshConnectErr = false, daemonConnectionError(err)
				})
			}
			if !daemonDelay(ctx, 2*time.Second) {
				break
			}
		}
	}()
	defer func() { <-done }()
	// Also reconcile periodically if a revision changes without a visible
	// event, or if a stream returns no machine events while reconnecting.
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	notify()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			if !daemonDelay(ctx, 150*time.Millisecond) {
				return
			}
		case <-tick.C:
		}
		check, cancel := context.WithTimeout(ctx, 12*time.Second)
		result, err := c.refreshInstalledSSHState(check, profile.Origin, profile.Token)
		cancel()
		if ctx.Err() != nil {
			return
		}
		runtime.update(func(s *daemonStatus) {
			switch {
			case err != nil:
				s.SSHErr = daemonConnectionError(err)
			case result != nil:
				now := time.Now().UTC()
				s.LastSSHSync, s.SSHAliasCount, s.SSHErr = &now, &result.Count, ""
				s.SSHAliasConflicts = result.Conflicts
			default:
				s.SSHErr = ""
			}
		})
	}
}

func daemonDelay(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func daemonConnectionError(err error) string {
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "Platform authorization ended; sign in again"
		case http.StatusNotFound:
			return "this Platform endpoint is unavailable"
		}
	}
	// Status IPC never echoes remote bodies, request headers or local paths.
	return "could not synchronize with the Platform"
}

func subscribeDaemonEvents(ctx context.Context, api *client, notify func(bool)) error {
	// Rotate the subscription so a half-open stream cannot permanently prevent
	// reconnecting. Always begin the new stream with a complete reconciliation.
	subscription, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	resp, err := api.request(subscription, http.MethodGet, "events", nil, http.Header{"Accept": {"text/event-stream"}})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return errors.New("unexpected event response")
	}
	notify(true)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if event, found := strings.CutPrefix(line, "event: "); found {
			switch event {
			case "machine", "binding", "operation", "worker", "runtime":
				notify(false)
			}
		}
	}
	return scanner.Err()
}
