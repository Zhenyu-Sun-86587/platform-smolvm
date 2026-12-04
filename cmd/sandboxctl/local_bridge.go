package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
	"sandbox-platform/internal/localbrowser"
)

const (
	bridgePath         = "local-bridge"
	bridgeMaximumBytes = 100 << 20
	bridgeMaximumPNG   = 16 << 20
	bridgeClipboardTTL = 2 * time.Minute
	bridgeAttempt      = 32 * time.Second
	bridgeFileRead     = "file_read"
	bridgeFileList     = "file_list"
	bridgeClipboardPNG = "clipboard_png"
	bridgeCurrentPNG   = "clipboard_current_png"
)

var bridgeRequestID = regexp.MustCompile(`^br_[0-9a-f]{32}$`)
var bridgeShareName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

type bridgeRequest struct {
	ID        string    `json:"request_id"`
	Device    string    `json:"device,omitempty"`
	Type      string    `json:"type"`
	Share     string    `json:"share,omitempty"`
	Head      int       `json:"head,omitempty"`
	Tail      int       `json:"tail,omitempty"`
	Range     string    `json:"range,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

type bridgeDelivery struct {
	bridgeRequest
	DeviceID      string `json:"device_id"`
	Source        string `json:"source_device_id,omitempty"`
	State         string `json:"state,omitempty"`
	GrantID       string `json:"grant_id,omitempty"`
	SourceBinding string `json:"source_binding,omitempty"`
}

type bridgeDevice struct {
	ID            string     `json:"device_id"`
	Label         string     `json:"label"`
	Platform      string     `json:"platform,omitempty"`
	ClientVersion string     `json:"client_version,omitempty"`
	Capabilities  []string   `json:"capabilities"`
	Enabled       bool       `json:"enabled"`
	Connected     bool       `json:"connected"`
	LastSeenAt    *time.Time `json:"last_seen_at,omitempty"`
}

type bridgeDeviceList struct {
	Devices        []bridgeDevice `json:"devices"`
	DefaultDevice  string         `json:"default_device_id,omitempty"`
	SourceDeviceID string         `json:"source_device_id,omitempty"`
	SourceBinding  string         `json:"source_binding,omitempty"`
}

func (c *client) localBridgeCommand() *cobra.Command {
	command := &cobra.Command{Use: "local", Aliases: []string{"local-bridge"}, Short: "Read content explicitly shared by an authorized device"}
	devices := c.bridgeDevicesCommand(bridgePath)
	device := &cobra.Command{Use: "device", Short: "Manage a browser-authorized device"}
	device.AddCommand(sub("revoke DEVICE_ID", "Revoke the specified device credential", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if !validResourceID(args[0]) {
			return errors.New("invalid device ID")
		}
		path := res("devices", args[0])
		var current struct {
			ID       string `json:"device_id"`
			Revision int64  `json:"revision"`
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
		defer cancel()
		if err := c.get(ctx, path, &current); err != nil {
			return err
		}
		if current.ID != args[0] || current.Revision < 1 {
			return errors.New("Platform returned an invalid device")
		}
		headers, err := c.intent(ctx, current.Revision)
		if err != nil {
			return err
		}
		response, err := c.request(ctx, http.MethodDelete, path, nil, headers)
		if err != nil {
			return err
		}
		response.Body.Close()
		return c.print(cmd, map[string]any{"device_id": current.ID, "revoked": true})
	}))
	command.AddCommand(devices, device, c.bridgeShares(), c.bridgeReadCommand(bridgeFileRead), c.bridgeReadCommand(bridgeFileList))
	clipboard := &cobra.Command{Use: "clipboard", Short: "Publish or fetch a user-selected PNG clipboard image"}
	clipboard.AddCommand(c.bridgeReadCommand(bridgeClipboardPNG), sub("publish PNG_FILE", "Share the selected PNG image for two minutes", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		profile, err := c.requireBridgeEnabled("")
		if err != nil {
			return err
		}
		fd, err := unix.Open(args[0], unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		file := os.NewFile(uintptr(fd), args[0])
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > bridgeMaximumPNG {
			return errors.New("clipboard image must be a regular PNG file no larger than 16 MiB")
		}
		data, err := io.ReadAll(io.LimitReader(file, bridgeMaximumPNG+1))
		if err != nil {
			return err
		}
		if len(data) > bridgeMaximumPNG || !validBridgePNG(data) {
			return errors.New("clipboard image must be a valid PNG of at most 16 MiB and 16 million pixels")
		}
		path, err := c.bridgeClipboardPath(profile.Origin, profile.DeviceID)
		if err != nil {
			return err
		}
		if err := writePrivate(path, data); err != nil {
			return err
		}
		return c.print(cmd, map[string]any{"published": true, "expires_at": time.Now().Add(bridgeClipboardTTL).UTC()})
	}))
	command.AddCommand(clipboard)
	return command
}

func (c *client) bridgeDevicesCommand(path string) *cobra.Command {
	return sub("devices", "List owner devices and live local-sharing capabilities", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
		defer cancel()
		list := bridgeDeviceList{Devices: []bridgeDevice{}}
		if err := c.get(ctx, path+"/devices", &list); err != nil {
			return err
		}
		if c.jsonOutput {
			return c.print(cmd, list)
		}
		output := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		fmt.Fprintln(output, "DEVICE\tLABEL\tENABLED\tCONNECTED\tSHARING")
		for _, device := range list.Devices {
			fmt.Fprintf(output, "%s\t%s\t%t\t%t\t%s\n", device.ID, strings.Join(strings.Fields(device.Label), " "),
				device.Enabled, device.Connected, strings.Join(device.Capabilities, ", "))
		}
		if err := output.Flush(); err != nil {
			return err
		}
		if path == guestBridgePath {
			if list.SourceDeviceID == "" {
				fmt.Fprintln(cmd.OutOrStdout(), "Source Unbound")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Source device", list.SourceDeviceID)
			}
		}
		if list.DefaultDevice != "" {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "Default device", list.DefaultDevice)
			return err
		}
		return nil
	})
}

func (c *client) setLocalBridge(settings *daemonSettings, enabled bool) error {
	if enabled {
		profile, err := c.connectionProfile()
		if err != nil || profile.DeviceID == "" {
			return errors.New("local bridge requires a browser-authorized device profile")
		}
		if settings.BridgeDevice != profile.DeviceID || settings.BridgeOrigin != profile.Origin {
			settings.Shares = nil
			settings.Browser = false
		}
		settings.BridgeDevice, settings.BridgeOrigin = profile.DeviceID, profile.Origin
	}
	settings.Bridge = enabled
	if !enabled {
		settings.Browser = false
	}
	return nil
}

func (c *client) requireBridgeEnabled(device string) (localProfile, error) {
	status, profile, _, err := c.daemonLocalStatus()
	if err != nil {
		return profile, err
	}
	if !status.Bridge || device != "" && device != profile.DeviceID {
		return profile, errors.New("local bridge is disabled for this device profile; use sandboxctl daemon settings --bridge=true")
	}
	return profile, nil
}

func (c *client) bridgeShares() *cobra.Command {
	command := &cobra.Command{Use: "share", Short: "Approve specific read-only files from this home directory"}
	command.AddCommand(sub("add NAME PATH", "Explicitly share one home-directory file with this account", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if !bridgeShareName.MatchString(args[0]) {
			return errors.New("invalid share name")
		}
		profile, err := c.requireBridgeEnabled("")
		if err != nil {
			return err
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		path, err := filepath.Abs(args[1])
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		file, err := openBridgeFile(home, relative)
		if err != nil {
			return fmt.Errorf("select a regular file inside your home directory: %w", err)
		}
		defer file.Close()
		if err := c.editDaemonSettings(cmd.Context(), func(settings *daemonSettings) error {
			if settings.BridgeDevice != profile.DeviceID || settings.BridgeOrigin != profile.Origin || !settings.Bridge {
				return errors.New("local bridge permission changed")
			}
			if len(settings.Shares) >= 64 && settings.Shares[args[0]] == "" {
				return errors.New("at most 64 files may be shared")
			}
			if settings.Shares == nil {
				settings.Shares = make(map[string]string)
			}
			settings.Shares[args[0]] = relative
			return nil
		}); err != nil {
			return err
		}
		return c.print(cmd, map[string]string{"share": args[0]})
	}))
	command.AddCommand(sub("remove NAME", "Revoke a local file share", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if err := c.editDaemonSettings(cmd.Context(), func(settings *daemonSettings) error {
			delete(settings.Shares, args[0])
			return nil
		}); err != nil {
			return err
		}
		return c.print(cmd, map[string]string{"removed": args[0]})
	}))
	command.AddCommand(sub("list", "List explicitly approved local share names", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		settings, err := c.readDaemonSettings()
		if err != nil {
			return err
		}
		return c.print(cmd, bridgeShareNames(settings))
	}))
	return command
}

func bridgeShareNames(settings daemonSettings) []string {
	names := make([]string, 0, len(settings.Shares))
	for name := range settings.Shares {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (c *client) bridgeReadCommand(kind string) *cobra.Command {
	return c.bridgeReadCommandAt(bridgePath, kind)
}

func (c *client) bridgeReadCommandAt(path, kind string) *cobra.Command {
	var request bridgeRequest
	var currentClipboard bool
	request.Type = kind
	use, description, args := "ls", "List approved file share names on the selected device", cobra.NoArgs
	if kind == bridgeFileRead {
		use, description, args = "read SHARE", "Read an approved file from the selected device", cobra.ExactArgs(1)
	} else if kind == bridgeClipboardPNG {
		use, description = "read", "Read the selected device's explicitly published PNG"
	}
	command := sub(use, description, args, func(cmd *cobra.Command, args []string) error {
		current := request
		if len(args) != 0 {
			current.Share = args[0]
			if !bridgeShareName.MatchString(current.Share) {
				return errors.New("select a shared name from sandboxctl local ls")
			}
		}
		if _, _, err := current.lineRange(); err != nil {
			return err
		}
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		current.ID = "br_" + hex.EncodeToString(id[:])
		lifetime := time.Minute
		if currentClipboard {
			current.Type, lifetime = bridgeCurrentPNG, 2700*time.Millisecond
		}
		current.ExpiresAt = time.Now().UTC().Add(lifetime)
		return c.readRemoteBridge(cmd, path, current)
	})
	command.Flags().StringVar(&request.Device, "device", "", "Select a device by ID, exact label or unique prefix")
	if kind == bridgeClipboardPNG && path == guestBridgePath {
		command.Flags().BoolVar(&currentClipboard, "current", false, "Read the current source device clipboard")
		_ = command.Flags().MarkHidden("current")
	}
	if kind == bridgeFileRead {
		command.Flags().IntVar(&request.Head, "head", 0, "Read the first N lines")
		command.Flags().IntVar(&request.Tail, "tail", 0, "Read the last N lines")
		command.Flags().StringVar(&request.Range, "range", "", "Read inclusive line range FIRST:LAST (1-based)")
		command.MarkFlagsMutuallyExclusive("head", "tail", "range")
	}
	return command
}

func bridgeJSONRequest(ctx context.Context, api *client, method, path string, value any) (*http.Response, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return api.request(ctx, method, path, bytes.NewReader(payload), http.Header{"Content-Type": {"application/json"}})
}

func (c *client) readRemoteBridge(cmd *cobra.Command, path string, request bridgeRequest) error {
	if path == guestBridgePath {
		reportGuestBridgeReceipt(cmd, request.ID, "")
	}
	ctx, cancel := context.WithDeadline(cmd.Context(), request.ExpiresAt)
	defer cancel()
	var selection bridgeDelivery
	for attempt := 0; ; attempt++ {
		call, cancelCall := context.WithTimeout(ctx, 12*time.Second)
		resp, err := bridgeJSONRequest(call, c, http.MethodPost, path+"/requests", request)
		if err != nil {
			cancelCall()
			var destination *apiError
			if attempt < 2 && (!errors.As(err, &destination) || destination.Status >= 500) && daemonDelay(ctx, 250*time.Millisecond) {
				continue
			}
			return err
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&selection)
		resp.Body.Close()
		cancelCall()
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusAccepted || selection.DeviceID == "" || selection.ID != request.ID {
			return errors.New("invalid Platform local bridge selection")
		}
		break
	}

	var headers http.Header
	if path == guestBridgePath && selection.GrantID != "" {
		reportGuestBridgeReceipt(cmd, request.ID, selection.GrantID)
		headers = http.Header{guestBridgeGrantHeader: {selection.GrantID}}
	}
	for retries := 0; ctx.Err() == nil; {
		resp, err := c.request(ctx, http.MethodGet, path+"/requests/"+request.ID, nil, headers)
		if err != nil {
			var failure *apiError
			if retries < 2 && (!errors.As(err, &failure) || failure.Status >= 500) && daemonDelay(ctx, 250*time.Millisecond) {
				retries++
				continue
			}
			return err
		}
		retries = 0
		if resp.StatusCode == http.StatusAccepted {
			resp.Body.Close()
			if !daemonDelay(ctx, 100*time.Millisecond) {
				break
			}
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Sandbox-Bridge-Device-ID") != selection.DeviceID {
			return errors.New("local bridge response device does not match the selected device")
		}
		if request.Type == bridgeFileList {
			var shares []string
			if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&shares); err != nil {
				return err
			}
			if c.jsonOutput {
				return c.print(cmd, map[string]any{"device_id": selection.DeviceID, "shares": shares})
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "Local device", selection.DeviceID)
			for _, share := range shares {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), share); err != nil {
					return err
				}
			}
			return nil
		}
		maximum := int64(bridgeMaximumBytes)
		if request.Type == bridgeClipboardPNG || request.Type == bridgeCurrentPNG {
			maximum = bridgeMaximumPNG
			if resp.Header.Get("Content-Type") != "image/png" {
				return errors.New("local bridge did not return a PNG image")
			}
		}
		if resp.ContentLength > maximum {
			return errors.New("local bridge result exceeds its size limit")
		}
		if c.jsonOutput {
			_ = json.NewEncoder(cmd.ErrOrStderr()).Encode(map[string]string{"device_id": selection.DeviceID})
		} else {
			fmt.Fprintln(cmd.ErrOrStderr(), "Local device", selection.DeviceID)
		}
		written, err := io.Copy(cmd.OutOrStdout(), io.LimitReader(resp.Body, maximum))
		if err != nil {
			return err
		}
		if written == maximum {
			if n, err := io.CopyN(io.Discard, resp.Body, 1); n > 0 || err != io.EOF {
				return errors.New("local bridge result exceeds its size limit")
			}
		}
		return nil
	}
	return ctx.Err()
}

func (c *client) pollLocalBridge(ctx context.Context, runtime *daemonRuntime, profile localProfile, browserEnabled bool) {
	api := profile.platformClient()
	const path = bridgePath + "/connect"
	capabilities := struct {
		Capabilities []string `json:"capabilities"`
	}{[]string{"files", bridgeClipboardPNG}}
	if canReadCurrentClipboard() {
		capabilities.Capabilities = append(capabilities.Capabilities, bridgeCurrentPNG)
	}
	var browserTasks sync.WaitGroup
	defer browserTasks.Wait()
	browserSlot := make(chan struct{}, 1)
	if browserEnabled {
		capabilities.Capabilities = append(capabilities.Capabilities, localbrowser.Capability)
	}
	defer func() {
		capabilities.Capabilities = []string{}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 1500*time.Millisecond)
		defer cancel()
		if response, err := bridgeJSONRequest(closeCtx, api, http.MethodPost, path, capabilities); err == nil {
			response.Body.Close()
		}
		if api.http != nil {
			api.http.CloseIdleConnections()
		}
	}()
	for ctx.Err() == nil {
		call, cancel := context.WithTimeout(ctx, bridgeAttempt)
		resp, err := bridgeJSONRequest(call, api, http.MethodPost, path, capabilities)
		var delivery bridgeDelivery
		received := false
		if err == nil {
			switch resp.StatusCode {
			case http.StatusNoContent:
			case http.StatusOK:
				err = json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&delivery)
				received = err == nil
			default:
				err = errors.New("unexpected bridge receive response")
			}
			resp.Body.Close()
		}
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			runtime.update(func(s *daemonStatus) {
				s.BridgeConnected, s.BridgeErr = false, daemonConnectionError(err)
			})
			if !daemonDelay(ctx, 2*time.Second) {
				return
			}
			continue
		}
		runtime.update(func(s *daemonStatus) {
			s.BridgeConnected, s.BridgeErr = true, ""
		})
		if received && bridgeRequestID.MatchString(delivery.ID) && delivery.DeviceID == profile.DeviceID &&
			time.Now().Before(delivery.ExpiresAt) && time.Until(delivery.ExpiresAt) <= 2*time.Minute {
			if delivery.Type == localbrowser.Capability {
				if browserEnabled {
					select {
					case browserSlot <- struct{}{}:
						browserTasks.Go(func() {
							defer func() { <-browserSlot }()
							if err := c.serveDeviceBrowser(ctx, api, delivery); err != nil && ctx.Err() == nil {
								slog.Warn("dedicated Chrome session failed", "error", err)
								runtime.update(func(s *daemonStatus) { s.BridgeErr = daemonConnectionError(err) })
							}
						})
					default:
					}
				}
			} else {
				c.deliverLocalBridge(ctx, api, delivery)
			}
		}
		// Avoid a hot loop against a server that does not hold empty requests.
		if !received && !daemonDelay(ctx, 250*time.Millisecond) {
			return
		}
	}
}

type bridgeReceipt struct {
	ContentType string
	Error       string
}

func (c *client) deliverLocalBridge(ctx context.Context, api *client, delivery bridgeDelivery) {
	transfer, cancel := context.WithDeadline(ctx, delivery.ExpiresAt)
	defer cancel()
	status, profile, settings, err := c.daemonLocalStatus()
	if err != nil || !status.Bridge || profile.DeviceID != delivery.DeviceID || profile.Token != api.token || profile.Origin != api.origin || profile.CertSHA256 != api.certSHA256 {
		putBridgeResult(transfer, api, delivery.ID, bridgeReceipt{Error: "BRIDGE_DISABLED"}, nil)
		return
	}
	authorized := func() bool {
		current, profile, latest, err := c.daemonLocalStatus()
		return err == nil && current.Bridge && profile.DeviceID == delivery.DeviceID &&
			profile.Token == api.token && profile.Origin == api.origin && profile.CertSHA256 == api.certSHA256 && latest.Shares[delivery.Share] == settings.Shares[delivery.Share]
	}
	// Cancel a transfer in progress if the authorized device or this file
	// approval changes, even when the network is still accepting the body.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for daemonDelay(transfer, 500*time.Millisecond) {
			if !authorized() {
				cancel()
				return
			}
		}
	}()
	defer func() {
		cancel()
		<-done
	}()
	result, file := c.stageLocalBridge(transfer, delivery, settings)
	if file != nil {
		defer file.Close()
	}
	if !authorized() {
		result = bridgeReceipt{Error: "BRIDGE_DISABLED"}
	}
	putBridgeResult(transfer, api, delivery.ID, result, file)
}

func putBridgeResult(ctx context.Context, api *client, id string, result bridgeReceipt, file *os.File) {
	var length int64
	if result.Error == "" {
		info, err := file.Stat()
		if err != nil || info.Size() > bridgeMaximumBytes {
			result.Error = "BRIDGE_LOCAL_FAILURE"
		} else {
			length = info.Size()
		}
	}
	for attempt := 0; attempt < 3 && ctx.Err() == nil; attempt++ {
		headers := make(http.Header)
		var reader io.Reader
		if result.Error != "" {
			headers.Set("X-Sandbox-Bridge-Error", result.Error)
		} else {
			reader = io.NewSectionReader(file, 0, length)
			headers.Set("Content-Length", strconv.FormatInt(length, 10))
			headers.Set("Content-Type", result.ContentType)
		}
		call, cancel := context.WithTimeout(ctx, bridgeAttempt)
		response, err := api.request(call, http.MethodPut, bridgePath+"/requests/"+id+"/result", reader, headers)
		if err == nil {
			response.Body.Close()
			cancel()
			return
		}
		cancel()
		var failure *apiError
		if errors.As(err, &failure) && failure.Status < 500 || !daemonDelay(ctx, 250*time.Millisecond) {
			return
		}
	}
}

func (c *client) stageLocalBridge(ctx context.Context, delivery bridgeDelivery, settings daemonSettings) (bridgeReceipt, *os.File) {
	failure := bridgeReceipt{Error: "BRIDGE_LOCAL_FAILURE"}
	dir, err := c.profileDirectory()
	if err != nil || !validResourceID(delivery.DeviceID) {
		return failure, nil
	}
	spool := filepath.Join(dir, "bridge-receipts-"+bridgeStorageKey(settings.BridgeOrigin, delivery.DeviceID))
	if ensurePrivateDirectory(spool) != nil || pruneBridgeReceipts(spool) != nil {
		return failure, nil
	}
	claim := filepath.Join(spool, delivery.ID)
	// The durable claim prevents re-reading across a process restart,
	// including after a partially completed local action.
	if err := os.Mkdir(claim, 0o700); err != nil {
		return failure, nil
	}
	if err := writePrivate(filepath.Join(claim, "expires"), []byte(delivery.ExpiresAt.Format(time.RFC3339Nano))); err != nil {
		return failure, nil
	}
	result, err := os.CreateTemp(dir, ".bridge-result-")
	if err != nil {
		return failure, nil
	}
	// Keep content open for retrying uploads, with automatic removal after
	// a process crash and no staged data left in the profile directory.
	if err := os.Remove(result.Name()); err != nil {
		result.Close()
		return failure, nil
	}
	contentType, code := c.captureBridgeResult(ctx, delivery, settings, result)
	return bridgeReceipt{ContentType: contentType, Error: code}, result
}

func pruneBridgeReceipts(spool string) error {
	entries, err := os.ReadDir(spool)
	if err != nil {
		return err
	}
	active := 0
	for _, entry := range entries {
		if !entry.IsDir() || !bridgeRequestID.MatchString(entry.Name()) {
			continue
		}
		claim := filepath.Join(spool, entry.Name())
		raw, err := readPrivate(filepath.Join(claim, "expires"), 100)
		expiry, parseErr := time.Parse(time.RFC3339Nano, string(raw))
		if err != nil || parseErr != nil {
			// Conservatively hold a claim that may have crashed before the
			// expiration record was committed for the maximum request TTL.
			info, infoErr := entry.Info()
			if infoErr != nil {
				return infoErr
			}
			expiry = info.ModTime().Add(2 * time.Minute)
		}
		if time.Now().After(expiry) {
			if err := os.RemoveAll(claim); err != nil {
				return err
			}
		} else {
			active++
		}
	}
	if active >= 256 {
		return errors.New("local bridge has too many live request receipts")
	}
	return nil
}

func (c *client) captureBridgeResult(ctx context.Context, delivery bridgeDelivery, settings daemonSettings, out io.Writer) (string, string) {
	switch delivery.Type {
	case bridgeFileList:
		if err := json.NewEncoder(out).Encode(bridgeShareNames(settings)); err != nil {
			return "", "BRIDGE_LOCAL_FAILURE"
		}
		return "application/octet-stream", ""
	case bridgeClipboardPNG, bridgeCurrentPNG:
		var data []byte
		var err error
		if delivery.Type == bridgeCurrentPNG {
			data, err = readCurrentClipboard(ctx)
		} else {
			data, err = c.readBridgeClipboard(settings.BridgeOrigin, delivery.DeviceID)
		}
		if err != nil {
			return "", "BRIDGE_CLIPBOARD_UNAVAILABLE"
		}
		if _, err := out.Write(data); err != nil {
			return "", "BRIDGE_LOCAL_FAILURE"
		}
		return "image/png", ""
	case bridgeFileRead:
		relative := settings.Shares[delivery.Share]
		if relative == "" {
			return "", "BRIDGE_SHARE_NOT_FOUND"
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "BRIDGE_FILE_UNAVAILABLE"
		}
		file, err := openBridgeFile(home, relative)
		if err != nil {
			return "", "BRIDGE_FILE_UNAVAILABLE"
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return "", "BRIDGE_FILE_UNAVAILABLE"
		}
		if info.Size() > bridgeMaximumBytes {
			return "", "BRIDGE_RESULT_TOO_LARGE"
		}
		first, last, err := delivery.lineRange()
		if err != nil {
			return "", "BRIDGE_INVALID_REQUEST"
		}
		if delivery.Tail > 0 {
			lines, err := scanBridgeLines(ctx, file, io.Discard, 0, 0)
			if err != nil {
				return "", "BRIDGE_FILE_UNAVAILABLE"
			}
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return "", "BRIDGE_FILE_UNAVAILABLE"
			}
			first, last = max(1, lines-delivery.Tail+1), lines
		}
		if _, err := scanBridgeLines(ctx, file, out, first, last); err != nil {
			return "", "BRIDGE_FILE_UNAVAILABLE"
		}
		return "application/octet-stream", ""
	default:
		return "", "BRIDGE_INVALID_REQUEST"
	}
}

func (r bridgeRequest) lineRange() (int, int, error) {
	const maxLines = bridgeMaximumBytes
	if r.Head < 0 || r.Head > maxLines || r.Tail < 0 || r.Tail > maxLines ||
		r.Head != 0 && r.Tail != 0 || r.Range != "" && (r.Head != 0 || r.Tail != 0) {
		return 0, 0, errors.New("select only one valid head, tail or range")
	}
	if r.Head != 0 {
		return 1, r.Head, nil
	}
	if r.Range != "" {
		first, last, split := strings.Cut(r.Range, ":")
		start, err1 := strconv.Atoi(first)
		end, err2 := strconv.Atoi(last)
		if !split || err1 != nil || err2 != nil || start < 1 || end < start || end > maxLines {
			return 0, 0, errors.New("use an inclusive line range FIRST:LAST with positive ascending line numbers")
		}
		return start, end, nil
	}
	return 1, maxLines, nil
}

func scanBridgeLines(ctx context.Context, in io.Reader, out io.Writer, first, last int) (int, error) {
	r := bufio.NewReader(io.LimitReader(in, bridgeMaximumBytes+1))
	line, size := 1, 0
	partialLine := false
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		data, err := r.ReadSlice('\n')
		size += len(data)
		if size > bridgeMaximumBytes {
			return 0, errors.New("local bridge file exceeds its size limit")
		}
		if line >= first && line <= last && len(data) != 0 {
			if _, err := out.Write(data); err != nil {
				return 0, err
			}
		}
		switch err {
		case nil:
			line++
			partialLine = false
			if last > 0 && line > last {
				return line - 1, nil
			}
		case bufio.ErrBufferFull:
			partialLine = true
		case io.EOF:
			if len(data) != 0 || partialLine {
				return line, nil
			}
			return line - 1, nil
		default:
			return 0, err
		}
	}
}

func openBridgeFile(home, relative string) (*os.File, error) {
	if !filepath.IsAbs(home) || relative == "" || relative == "." || filepath.IsAbs(relative) ||
		filepath.Clean(relative) != relative || relative == ".." || strings.HasPrefix(relative, "../") {
		return nil, errors.New("file is outside the home directory")
	}
	fd, err := unix.Open(home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	parts := strings.Split(relative, "/")
	for i, part := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, flags, 0)
		if err != nil {
			return nil, err
		}
		_ = unix.Close(fd)
		fd = next
	}
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return nil, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, errors.New("only regular files may be shared")
	}
	file := os.NewFile(uintptr(fd), relative)
	fd = -1
	return file, nil
}

func (c *client) bridgeClipboardPath(origin, device string) (string, error) {
	if !validResourceID(device) {
		return "", errors.New("invalid clipboard device ID")
	}
	dir, err := c.profileDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "clipboard-"+bridgeStorageKey(origin, device)+".png"), nil
}

func bridgeStorageKey(origin, device string) string {
	digest := sha256.Sum256([]byte(origin + "\x00" + device))
	return hex.EncodeToString(digest[:16])
}

func (c *client) readBridgeClipboard(origin, device string) ([]byte, error) {
	path, err := c.bridgeClipboardPath(origin, device)
	if err != nil {
		return nil, err
	}
	// Stamp and read the same opened file to avoid confusing concurrent
	// publications. The private parent keeps its contents local to the user.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 ||
		info.Size() > bridgeMaximumPNG || time.Since(info.ModTime()) >= bridgeClipboardTTL {
		return nil, errors.New("no current clipboard PNG")
	}
	data, err := io.ReadAll(io.LimitReader(file, bridgeMaximumPNG+1))
	if err != nil || len(data) > bridgeMaximumPNG || !validBridgePNG(data) {
		return nil, errors.New("invalid current clipboard PNG")
	}
	return data, nil
}

func validBridgePNG(data []byte) bool {
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width > 16_000_000/config.Height {
		return false
	}
	_, err = png.Decode(bytes.NewReader(data))
	return err == nil
}
