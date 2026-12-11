package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
	"sandbox-platform/internal/localbrowser"
)

func (c *client) browserWebsocket(ctx context.Context, path string) (*websocket.Conn, error) {
	target, err := c.endpoint(path)
	if err != nil {
		return nil, err
	}
	if target.Scheme == "https" {
		target.Scheme = "wss"
	} else {
		target.Scheme = "ws"
	}
	headers := make(http.Header)
	if c.token != "" {
		headers.Set("Authorization", "Bearer "+c.token)
	}
	conn, response, err := websocket.Dial(ctx, target.String(), &websocket.DialOptions{
		HTTPClient: c.http, HTTPHeader: headers,
	})
	if err != nil && response != nil && response.StatusCode >= 400 {
		defer response.Body.Close()
		return nil, readAPIError(response)
	}
	return conn, err
}

// The local listener accepts exactly one Playwright connection, on a random
// path. It forwards through the attested relay and never publishes a host port.
func (c *client) guestBrowserCommand() *cobra.Command {
	return sub("browser DEVICE", "Connect to the authorized device's dedicated Chrome", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
		defer cancel()
		upstream, err := c.browserWebsocket(ctx, guestBridgePath+"/browser/"+url.PathEscape(args[0]))
		if err != nil {
			return err
		}
		defer upstream.CloseNow()
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return err
		}
		defer listener.Close()
		var token [16]byte
		if _, err := rand.Read(token[:]); err != nil {
			return err
		}
		path := hex.EncodeToString(token[:])
		connected := make(chan struct{})
		var used atomic.Bool
		server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/"+path || r.URL.RawQuery != "" || r.Header.Get("Origin") != "" {
				http.NotFound(w, r)
				return
			}
			if !used.CompareAndSwap(false, true) {
				http.Error(w, "browser connection already in use", http.StatusConflict)
				return
			}
			defer close(connected)
			conn, err := websocket.Accept(w, r, nil)
			if err == nil {
				localbrowser.Relay(ctx, conn, upstream)
			}
		})}
		defer server.Close()
		served := make(chan error, 1)
		go func() { served <- server.Serve(listener) }()
		if err := json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{
			"cdp_url": "ws://" + listener.Addr().String() + "/" + path,
		}); err != nil {
			return err
		}
		select {
		case <-connected:
			return nil
		case err := <-served:
			return err
		case <-ctx.Done():
			return nil
		}
	})
}

func chromeExecutable() (string, error) {
	if runtime.GOOS == "darwin" {
		const chrome = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
		if _, err := os.Stat(chrome); err == nil {
			return chrome, nil
		}
	}
	for _, name := range []string{"google-chrome", "chromium", "chromium-browser"} {
		if binary, err := exec.LookPath(name); err == nil {
			return binary, nil
		}
	}
	return "", errors.New("install Google Chrome or Chromium to share a dedicated browser")
}

func readChromeCDP(profile string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
	if err != nil {
		return "", err
	}
	parts := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(parts) != 2 {
		return "", errors.New("invalid dedicated Chrome DevTools endpoint")
	}
	port, err := strconv.ParseUint(parts[0], 10, 16)
	if err != nil || port == 0 || !strings.HasPrefix(parts[1], "/devtools/browser/") ||
		strings.ContainsAny(parts[1], "?#\r\n") {
		return "", errors.New("invalid dedicated Chrome DevTools endpoint")
	}
	return (&url.URL{Scheme: "ws", Host: net.JoinHostPort("127.0.0.1", parts[0]), Path: parts[1]}).String(), nil
}

type chromeStderr struct {
	first []byte
	line  []byte
	fatal string
}

func (out *chromeStderr) Write(data []byte) (int, error) {
	const limit = 2048
	size := len(data)
	out.first = append(out.first, data[:min(size, limit-len(out.first))]...)
	for len(data) != 0 && out.fatal == "" {
		part, rest, newline := bytes.Cut(data, []byte{'\n'})
		out.line = append(out.line, part[:min(len(part), limit-len(out.line))]...)
		if newline {
			if bytes.Contains(out.line, []byte("FATAL")) {
				out.fatal = strings.TrimSpace(string(out.line))
			}
			out.line = out.line[:0]
		}
		data = rest
	}
	return size, nil
}

func (out *chromeStderr) detail() string {
	if out.fatal != "" {
		return out.fatal
	}
	if bytes.Contains(out.line, []byte("FATAL")) {
		return strings.TrimSpace(string(out.line))
	}
	return strings.TrimSpace(string(out.first))
}

func (c *client) serveDeviceBrowser(ctx context.Context, api *client, delivery bridgeDelivery) error {
	binary, err := chromeExecutable()
	if err != nil {
		return err
	}
	// Only one Guest can control the dedicated device profile at once.
	ctx, cancel := context.WithDeadline(ctx, delivery.ExpiresAt)
	defer cancel()
	lock, err := c.lockProfile(ctx, ".browser-"+delivery.DeviceID+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	profile := filepath.Join(filepath.Dir(lock.Name()), "chrome-"+delivery.DeviceID)
	if err := os.Mkdir(profile, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(profile)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("dedicated Chrome profile must be a private directory")
	}
	if err := os.Remove(filepath.Join(profile, "DevToolsActivePort")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	browser := exec.CommandContext(ctx, binary, "--user-data-dir="+profile, "--headless=new",
		"--remote-debugging-address=127.0.0.1", "--remote-debugging-port=0", "--no-first-run", "about:blank")
	browser.Env = localClientProcessEnv()
	var diagnostics chromeStderr
	browser.Stderr = &diagnostics
	browser.Cancel = func() error { return browser.Process.Signal(syscall.SIGTERM) }
	browser.WaitDelay = 2 * time.Second
	if err := browser.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- browser.Wait() }()
	defer func() {
		cancel()
		<-exited
	}()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	started, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	for {
		target, err := readChromeCDP(profile)
		if err == nil {
			chrome, _, err := websocket.Dial(started, target, &websocket.DialOptions{
				HTTPClient: &http.Client{Transport: &http.Transport{Proxy: nil}},
			})
			if err != nil {
				return err
			}
			defer chrome.CloseNow()
			remote, err := api.browserWebsocket(started, bridgePath+"/requests/"+delivery.ID+"/browser")
			if err != nil {
				return err
			}
			localbrowser.Relay(ctx, chrome, remote)
			return nil
		}
		select {
		case err := <-exited:
			exited <- err
			detail := diagnostics.detail()
			if detail != "" {
				return fmt.Errorf("dedicated Chrome exited before opening DevTools: %v. %s", err, detail)
			}
			return fmt.Errorf("dedicated Chrome exited before opening DevTools: %v", err)
		case <-started.Done():
			return started.Err()
		case <-poll.C:
		}
	}
}
