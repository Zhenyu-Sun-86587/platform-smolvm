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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

const daemonIPCVersion = 1

type daemonSettings struct {
	APIURL       string            `json:"api_url,omitempty"`
	DeviceName   string            `json:"device_name,omitempty"`
	SSHSync      bool              `json:"ssh_sync_enabled"`
	Browser      bool              `json:"browser_enabled,omitempty"`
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
	Browser           bool       `json:"browser_enabled"`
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
	err = readPrivateJSON(filepath.Join(dir, "daemon.json"), 64<<10, &settings)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return settings, err
}

func (c *client) editDaemonSettings(ctx context.Context, edit func(*daemonSettings) error) error {
	lock, err := c.lockProfile(ctx, ".daemon-settings.lock")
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
	return writePrivateJSON(filepath.Join(filepath.Dir(lock.Name()), "daemon.json"), settings)
}

func (c *client) daemonLocalStatus() (daemonStatus, localProfile, daemonSettings, error) {
	status := daemonStatus{Version: daemonIPCVersion, Profile: c.profileName}
	settings, err := c.readDaemonSettings()
	if err != nil {
		return status, localProfile{}, settings, err
	}
	profile, err := c.connectionProfile()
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
	status.Browser = status.Bridge && settings.Browser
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
	err = protectedLocalPath(filepath.Dir(path), os.ModeDir, 0077)
	if err == nil {
		err = protectedLocalPath(path, os.ModeSocket, 0077)
	}
	if errors.Is(err, os.ErrNotExist) {
		return daemonStatus{}, errDaemonStopped
	}
	if err != nil {
		return daemonStatus{}, err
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
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	startLock, err := c.lockProfile(wait, ".daemon-start.lock")
	if err != nil {
		return daemonStatus{}, err
	}
	defer startLock.Close()
	for {
		if _, err := c.daemonCall(wait, "stop"); err != nil && !errors.Is(err, errDaemonStopped) {
			return daemonStatus{}, err
		}
		probeCtx, stopProbe := context.WithTimeout(wait, 120*time.Millisecond)
		lock, err := c.lockProfile(probeCtx, ".daemon-run.lock")
		stopProbe()
		if err == nil {
			_ = lock.Close()
			status, statusErr := c.daemonObservedStatus(wait)
			if statusErr != nil {
				return daemonStatus{}, statusErr
			}
			if status.Running {
				return status, errors.New("daemon is still running after stop")
			}
			return status, nil
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			return daemonStatus{}, err
		}
		if wait.Err() != nil {
			return daemonStatus{}, wait.Err()
		}
	}
}

func (c *client) daemonStart(ctx context.Context) (daemonStatus, error) {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lock, err := c.lockProfile(wait, ".daemon-start.lock")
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
	readyR, readyW, err := os.Pipe()
	if err != nil {
		return daemonStatus{}, err
	}
	defer readyR.Close()
	args := []string{"--config-dir", base, "--profile", c.profileName, "daemon", "run"}
	if c.certSHA256 != "" {
		args = append(args, "--cert-sha256", c.certSHA256)
	}
	process := exec.Command(binary, args...)
	process.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	process.ExtraFiles = []*os.File{readyW}
	process.Env = append(localClientProcessEnv(), "POCK_DAEMON_READY_FD=3")
	if err := process.Start(); err != nil {
		_ = readyW.Close()
		return daemonStatus{}, err
	}
	_ = readyW.Close()
	exited := make(chan error, 1)
	go func() { exited <- process.Wait() }()
	ready := make(chan bool, 1)
	go func() {
		var buf [1]byte
		n, _ := readyR.Read(buf[:])
		ready <- n > 0
	}()
	select {
	case ok := <-ready:
		if !ok {
			select {
			case err := <-exited:
				return daemonStatus{}, fmt.Errorf("daemon exited during startup: %v; try pock daemon run", err)
			case <-wait.Done():
				return daemonStatus{}, wait.Err()
			}
		}
	case err := <-exited:
		return daemonStatus{}, fmt.Errorf("daemon exited during startup: %v; try pock daemon run", err)
	case <-wait.Done():
		return daemonStatus{}, wait.Err()
	}
	status, err = c.daemonObservedStatus(wait)
	if err != nil {
		return daemonStatus{}, err
	}
	if !status.Running {
		select {
		case exitErr := <-exited:
			return daemonStatus{}, fmt.Errorf("daemon exited after signaling ready: %v; try pock daemon run", exitErr)
		default:
			return daemonStatus{}, errors.New("daemon is not running after signaling ready; try pock daemon run")
		}
	}
	return status, nil
}

func takeDaemonReadyPipe() *os.File {
	raw := os.Getenv("POCK_DAEMON_READY_FD")
	_ = os.Unsetenv("POCK_DAEMON_READY_FD")
	if raw == "" {
		return nil
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return nil
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "daemon-ready")
}

func notifyDaemonReady(readyPipe *os.File) {
	if readyPipe == nil {
		return
	}
	_, _ = readyPipe.Write([]byte("1"))
	_ = readyPipe.Close()
}

func localClientProcessEnv() []string {
	env := make([]string, 0)
	for _, pair := range os.Environ() {
		name, _, _ := strings.Cut(pair, "=")
		switch name {
		case "SANDBOX_TOKEN", "SANDBOX_URL", "SANDBOX_CA_FILE", "POCK_DAEMON_READY_FD":
			continue
		}
		env = append(env, pair)
	}
	return env
}

func (c *client) daemonCommand() *cobra.Command {
	command := &cobra.Command{Use: "daemon", Short: "Manage the per-user Platform daemon"}
	var sshSync, bridge, browser bool
	settings := sub("settings", "Read or change independent daemon feature settings", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		sshChanged := cmd.Flags().Changed("ssh-sync")
		bridgeChanged := cmd.Flags().Changed("bridge")
		browserChanged := cmd.Flags().Changed("browser")
		if sshChanged || bridgeChanged || browserChanged {
			err := c.editDaemonSettings(cmd.Context(), func(settings *daemonSettings) error {
				if sshChanged {
					settings.SSHSync = sshSync
				}
				if bridgeChanged {
					if err := c.setLocalBridge(settings, bridge); err != nil {
						return err
					}
				}
				if browserChanged && browser {
					if !settings.Bridge {
						return errors.New("enable the local bridge on this device before sharing Chrome")
					}
					if _, err := chromeExecutable(); err != nil {
						return err
					}
				}
				if browserChanged {
					settings.Browser = browser
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		return c.daemonStatusCommand(c.daemonObservedStatus)(cmd, nil)
	})
	settings.Flags().BoolVar(&sshSync, "ssh-sync", true, "Set background OpenSSH Include synchronization")
	settings.Flags().BoolVar(&bridge, "bridge", false, "Set owner-device local sharing")
	settings.Flags().BoolVar(&browser, "browser", false, "Allow access to this device’s dedicated Chrome profile")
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
	readyPipe := takeDaemonReadyPipe()
	if readyPipe != nil {
		defer readyPipe.Close()
	}
	lockCtx, unlock := context.WithTimeout(parent, time.Second)
	lock, err := c.lockProfile(lockCtx, ".daemon-run.lock")
	unlock()
	if err != nil {
		return fmt.Errorf("acquire local daemon lock: %w", err)
	}
	defer lock.Close()
	status, _, _, err := c.daemonLocalStatus()
	if err != nil {
		return err
	}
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
	var supervisor daemonWorker
	supervisor.start(ctx, func(work context.Context) { c.superviseDaemon(work, runtime) })
	defer supervisor.stop()
	onStop := context.AfterFunc(ctx, func() { listener.Close() })
	defer onStop()
	notifyDaemonReady(readyPipe)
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
					status.SSHSync, status.Bridge, status.Browser = local.SSHSync, local.Bridge, local.Browser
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
	group  sync.WaitGroup
}

func (worker *daemonWorker) start(parent context.Context, run func(context.Context)) {
	ctx, cancel := context.WithCancel(parent)
	worker.cancel = cancel
	worker.group.Go(func() { run(ctx) })
}

func (worker *daemonWorker) stop() {
	if worker.cancel != nil {
		worker.cancel()
		worker.group.Wait()
		worker.cancel = nil
	}
}

func (c *client) superviseDaemon(ctx context.Context, runtime *daemonRuntime) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var previous localProfile
	var previousBrowser bool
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
		if identityChanged || !wantBridge || local.Browser != previousBrowser {
			bridge.stop()
		}
		runtime.update(func(current *daemonStatus) {
			if err != nil {
				runtime.sshConnected, runtime.sshConnectErr = false, "could not read local daemon settings"
				current.BridgeConnected, current.BridgeErr = false, "could not read local daemon settings"
				return
			}
			current.Saved, current.Origin, current.deviceProfile = local.Saved, local.Origin, local.deviceProfile
			current.SSHSync, current.Bridge, current.Browser = local.SSHSync, local.Bridge, local.Browser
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
		previous, previousBrowser = profile, local.Browser
		if wantSSH && ssh.cancel == nil {
			ssh.start(ctx, func(work context.Context) { c.watchDaemonSSH(work, runtime, profile) })
		}
		if wantBridge && bridge.cancel == nil {
			bridge.start(ctx, func(work context.Context) { c.pollLocalBridge(work, runtime, profile, local.Browser) })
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
	var subscription daemonWorker
	subscription.start(ctx, func(ctx context.Context) {
		api := profile.platformClient()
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
	})
	defer subscription.stop()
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
	select {
	case <-ctx.Done():
		return false
	case <-time.After(duration):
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
