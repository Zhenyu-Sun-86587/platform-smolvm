package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

const (
	localBridgePath        = "/v1/local-bridge"
	bridgePollTime         = 25 * time.Second
	bridgePresenceTime     = 40 * time.Second
	bridgeLeaseTime        = 2 * time.Second
	bridgeMaxLifetime      = 2 * time.Minute
	bridgeReplayTime       = 2 * time.Minute
	bridgeMaxResult        = 100 << 20
	bridgeMaxClipboard     = 16 << 20
	bridgeMaxShareList     = 16 << 10
	bridgeMaxStored        = 4 * bridgeMaxResult
	bridgeMaxRequests      = 128
	bridgeMaxOwnerRequests = 24
)

var (
	bridgeIDPattern    = regexp.MustCompile(`^br_[0-9a-f]{32}$`)
	bridgeSharePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	bridgeClientErrors = map[string]string{
		"BRIDGE_DISABLED":              "the selected device disabled local bridging",
		"BRIDGE_SHARE_NOT_FOUND":       "the selected device did not share that file",
		"BRIDGE_INVALID_REQUEST":       "the selected device rejected the request",
		"BRIDGE_FILE_UNAVAILABLE":      "the selected device could not read the shared file",
		"BRIDGE_RESULT_TOO_LARGE":      "the result exceeds the local bridge transfer limit",
		"BRIDGE_CLIPBOARD_UNAVAILABLE": "the selected device has no shared PNG",
		"BRIDGE_LOCAL_FAILURE":         "the selected device could not finish the request",
	}
)

type bridgeInput struct {
	RequestID string    `json:"request_id"`
	Device    string    `json:"device,omitempty"`
	Type      string    `json:"type"`
	Share     string    `json:"share,omitempty"`
	Head      int       `json:"head,omitempty"`
	Tail      int       `json:"tail,omitempty"`
	Range     string    `json:"range,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

type bridgeDelivery struct {
	RequestID      string    `json:"request_id"`
	DeviceID       string    `json:"device_id"`
	SourceDeviceID string    `json:"source_device_id,omitempty"`
	Type           string    `json:"type"`
	Share          string    `json:"share,omitempty"`
	Head           int       `json:"head,omitempty"`
	Tail           int       `json:"tail,omitempty"`
	Range          string    `json:"range,omitempty"`
	ExpiresAt      time.Time `json:"expires_at"`
}

type bridgeStatus struct {
	RequestID      string    `json:"request_id"`
	DeviceID       string    `json:"device_id"`
	SourceDeviceID string    `json:"source_device_id,omitempty"`
	Type           string    `json:"type"`
	ExpiresAt      time.Time `json:"expires_at"`
	State          string    `json:"state"`
}

type bridgeDeviceKey struct{ owner, device string }

type bridgePresence struct {
	credential   string
	capabilities []string
	seen         time.Time
}

type bridgeRequestKey struct{ owner, id string }

type bridgeRequest struct {
	input            bridgeInput
	delivery         bridgeDelivery
	source           auth.Principal
	targetCredential string
	redeliverAt      time.Time
	uploading        bool
	result           *bridgeResult
}

type bridgeResult struct {
	err     error
	file    *os.File
	size    int64
	readers int
}

type localBridge struct {
	mu       sync.Mutex
	changed  chan struct{}
	presence map[bridgeDeviceKey]*bridgePresence
	requests map[bridgeRequestKey]*bridgeRequest
	uploads  chan struct{}
	stored   int64
}

func (s *Server) localBridgeRoutes() {
	b := &localBridge{
		changed:  make(chan struct{}),
		presence: make(map[bridgeDeviceKey]*bridgePresence),
		requests: make(map[bridgeRequestKey]*bridgeRequest),
		uploads:  make(chan struct{}, 4),
	}
	s.bridge = b
	s.route("POST "+localBridgePath+"/connect", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return b.connect(s, w, r, p)
	})
	s.route("GET "+localBridgePath+"/devices", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return b.devices(s, w, r, p)
	})
	s.route("POST "+localBridgePath+"/requests", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return b.submit(s, w, r, p)
	})
	s.route("GET "+localBridgePath+"/requests/{request}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return b.get(s, w, r, p)
	})
	s.route("PUT "+localBridgePath+"/requests/{request}/result", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return b.put(s, w, r, p)
	})
}

func bridgeFailure(code, message string) error {
	return &lifecycle.Failure{Code: code, Message: message}
}

func bridgeCurrentPrincipal(s *Server, r *http.Request, admitted auth.Principal) error {
	current, _, err := s.authenticate(r)
	if err != nil {
		return err
	}
	if current != admitted {
		return auth.ErrForbidden
	}
	return nil
}

func (b *localBridge) notifyLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *localBridge) connect(s *Server, w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if p.DeviceID == "" {
		return auth.ErrForbidden
	}
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	var input struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := enrollmentJSON(w, r, &input, 1024); err != nil {
		return err
	}
	if len(input.Capabilities) > 2 {
		return registry.ErrInvalid
	}
	slices.Sort(input.Capabilities)
	for index, value := range input.Capabilities {
		if value != "files" && value != "clipboard_png" || index > 0 && value == input.Capabilities[index-1] {
			return registry.ErrInvalid
		}
	}
	key := bridgeDeviceKey{p.ID, p.DeviceID}
	now := time.Now()
	presence := &bridgePresence{credential: p.CredentialID, capabilities: input.Capabilities, seen: now}
	b.mu.Lock()
	for k, old := range b.presence {
		if now.Sub(old.seen) > 5*time.Minute {
			delete(b.presence, k)
		}
	}
	b.presence[key] = presence
	b.notifyLocked()
	b.mu.Unlock()

	if len(input.Capabilities) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), bridgePollTime)
	defer cancel()
	tick := time.NewTicker(bridgeLeaseTime)
	defer tick.Stop()
	for {
		if err := bridgeCurrentPrincipal(s, r, p); err != nil {
			return err
		}
		b.mu.Lock()
		if b.presence[key] != presence {
			b.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		now := time.Now()
		var next *bridgeRequest
		for id, item := range b.requests {
			if id.owner == p.ID && item.targetCredential == p.CredentialID &&
				item.result == nil && !item.uploading && now.Before(item.delivery.ExpiresAt) &&
				!now.Before(item.redeliverAt) && slices.Contains(input.Capabilities, bridgeCapability(item.input.Type)) &&
				(next == nil || item.delivery.ExpiresAt.Before(next.delivery.ExpiresAt)) {
				next = item
			}
		}
		if next != nil {
			next.redeliverAt = now.Add(bridgeLeaseTime)
			delivery := next.delivery
			b.mu.Unlock()
			if err := s.CheckAccessPrincipal(r.Context(), next.source, ""); err != nil {
				if errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, auth.ErrForbidden) {
					b.mu.Lock()
					if next.result == nil && !next.uploading {
						next.result = &bridgeResult{err: auth.ErrForbidden}
					}
					b.notifyLocked()
					b.mu.Unlock()
					continue
				}
				return err
			}
			return write(w, http.StatusOK, delivery)
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			if r.Context().Err() == nil {
				w.WriteHeader(http.StatusNoContent)
			}
			return nil
		case <-changed:
		case <-tick.C:
		}
	}
}

func bridgeCapability(kind string) string {
	switch kind {
	case "file_read", "file_list":
		return "files"
	case "clipboard_png":
		return "clipboard_png"
	default:
		return ""
	}
}

func bridgeValidate(input bridgeInput) error {
	if !bridgeIDPattern.MatchString(input.RequestID) || bridgeCapability(input.Type) == "" ||
		len(input.Device) > 128 || strings.ContainsFunc(input.Device, unicode.IsControl) {
		return registry.ErrInvalid
	}
	lineModes := 0
	for _, lines := range []int{input.Head, input.Tail} {
		if lines < 0 || lines > bridgeMaxResult {
			return registry.ErrInvalid
		}
		if lines != 0 {
			lineModes++
		}
	}
	if input.Range != "" {
		lineModes++
		start, end, ok := strings.Cut(input.Range, ":")
		first, firstErr := strconv.Atoi(start)
		last, lastErr := strconv.Atoi(end)
		if !ok || firstErr != nil || lastErr != nil || first < 1 || last < first || last > bridgeMaxResult {
			return registry.ErrInvalid
		}
	}
	if input.Type != "file_read" {
		if lineModes > 0 || input.Share != "" {
			return registry.ErrInvalid
		}
		return nil
	}
	if lineModes > 1 || !bridgeSharePattern.MatchString(input.Share) {
		return registry.ErrInvalid
	}
	return nil
}

func (b *localBridge) deviceViews(s *Server, r *http.Request, p auth.Principal) ([]registry.Device, error) {
	devices, err := s.DB.ListDevices(r.Context(), p.ID)
	if err != nil {
		return nil, err
	}
	if devices == nil {
		devices = []registry.Device{}
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for index := range devices {
		device := &devices[index]
		presence := b.presence[bridgeDeviceKey{p.ID, device.ID}]
		if presence == nil || device.CredentialID != presence.credential {
			continue
		}
		if device.LastSeenAt.Before(presence.seen) {
			device.LastSeenAt = presence.seen
		}
		if device.Enabled && now.Sub(presence.seen) <= bridgePresenceTime {
			device.Connected = true
			device.Capabilities = append([]string{}, presence.capabilities...)
		}
	}
	return devices, nil
}

func bridgeDefaultDevice(devices []registry.Device, capability string) string {
	var latest registry.Device
	for _, device := range devices {
		if device.Enabled && device.Connected && len(device.Capabilities) > 0 &&
			(capability == "" || slices.Contains(device.Capabilities, capability)) &&
			(latest.ID == "" || device.LastSeenAt.After(latest.LastSeenAt)) {
			latest = device
		}
	}
	return latest.ID
}

func bridgeSelectDevice(devices []registry.Device, selector, source, capability string) (registry.Device, error) {
	if selector == "" {
		selector = source
		if selector == "" {
			selector = bridgeDefaultDevice(devices, capability)
			if selector == "" {
				return registry.Device{}, bridgeFailure("BRIDGE_DEVICE_OFFLINE", "no available device has the requested capability")
			}
		}
	}
	match := func(check func(registry.Device) bool) []registry.Device {
		var matched []registry.Device
		for _, device := range devices {
			if check(device) {
				matched = append(matched, device)
			}
		}
		return matched
	}
	matches := match(func(device registry.Device) bool { return device.ID == selector })
	if len(matches) == 0 && selector != source {
		matches = match(func(device registry.Device) bool { return device.Label == selector })
		if len(matches) == 0 {
			matches = match(func(device registry.Device) bool {
				return strings.HasPrefix(device.ID, selector) || strings.HasPrefix(device.Label, selector)
			})
		}
	}
	if len(matches) != 1 {
		if len(matches) > 1 {
			return registry.Device{}, bridgeFailure("BRIDGE_DEVICE_AMBIGUOUS", "more than one device matches; specify an exact device ID")
		}
		return registry.Device{}, bridgeFailure("BRIDGE_DEVICE_NOT_FOUND", "no enrolled device matches")
	}
	device := matches[0]
	switch {
	case !device.Enabled:
		return registry.Device{}, bridgeFailure("BRIDGE_DEVICE_DISABLED", "the requested device credential is inactive")
	case !device.Connected:
		return registry.Device{}, bridgeFailure("BRIDGE_DEVICE_OFFLINE", "the requested device is offline")
	case !slices.Contains(device.Capabilities, capability):
		return registry.Device{}, bridgeFailure("BRIDGE_CAPABILITY_DISABLED", "the requested device has not enabled this capability")
	default:
		return device, nil
	}
}

func (b *localBridge) devices(s *Server, w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	devices, err := b.deviceViews(s, r, p)
	if err != nil {
		return err
	}
	defaultDevice := p.DeviceID
	if defaultDevice == "" {
		defaultDevice = bridgeDefaultDevice(devices, "")
	}
	return write(w, http.StatusOK, struct {
		Devices         []registry.Device `json:"devices"`
		DefaultDeviceID string            `json:"default_device_id,omitempty"`
	}{Devices: devices, DefaultDeviceID: defaultDevice})
}

func bridgePending(item *bridgeRequest) bridgeStatus {
	state := "queued"
	if !item.redeliverAt.IsZero() {
		state = "delivered"
	}
	if item.result != nil {
		state = "complete"
	}
	return bridgeStatus{
		RequestID: item.delivery.RequestID, DeviceID: item.delivery.DeviceID,
		SourceDeviceID: item.delivery.SourceDeviceID, Type: item.delivery.Type,
		ExpiresAt: item.delivery.ExpiresAt, State: state,
	}
}

func bridgeExpired() error {
	return bridgeFailure("BRIDGE_REQUEST_EXPIRED", "the bridge request has expired")
}

func (b *localBridge) submit(s *Server, w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	var input bridgeInput
	if err := enrollmentJSON(w, r, &input, 4096); err != nil {
		return err
	}
	input.ExpiresAt = input.ExpiresAt.UTC()
	if err := bridgeValidate(input); err != nil {
		return err
	}
	key := bridgeRequestKey{p.ID, input.RequestID}
	devices, err := b.deviceViews(s, r, p)
	if err != nil {
		return err
	}
	status, err := b.queue(key, input, p, devices)
	if err != nil {
		return err
	}
	w.Header().Set("Location", localBridgePath+"/requests/"+input.RequestID)
	return write(w, http.StatusAccepted, status)
}

func (b *localBridge) queue(key bridgeRequestKey, input bridgeInput, p auth.Principal, devices []registry.Device) (bridgeStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if item := b.requests[key]; item != nil {
		switch {
		case item.source.CredentialID != p.CredentialID, item.input != input:
			return bridgeStatus{}, registry.ErrIdempotency
		case !now.Before(item.delivery.ExpiresAt):
			return bridgeStatus{}, bridgeExpired()
		default:
			return bridgePending(item), nil
		}
	}
	if !now.Before(input.ExpiresAt) {
		return bridgeStatus{}, bridgeExpired()
	}
	if input.ExpiresAt.Sub(now) > bridgeMaxLifetime {
		return bridgeStatus{}, registry.ErrInvalid
	}
	capability := bridgeCapability(input.Type)
	device, err := bridgeSelectDevice(devices, input.Device, p.DeviceID, capability)
	if err != nil {
		return bridgeStatus{}, err
	}
	current := b.presence[bridgeDeviceKey{p.ID, device.ID}]
	if current == nil || current.credential != device.CredentialID || now.Sub(current.seen) > bridgePresenceTime {
		return bridgeStatus{}, bridgeFailure("BRIDGE_DEVICE_OFFLINE", "the requested device is offline")
	}
	if !slices.Contains(current.capabilities, capability) {
		return bridgeStatus{}, bridgeFailure("BRIDGE_CAPABILITY_DISABLED", "the requested device has not enabled this capability")
	}
	ownerRequests := 0
	for id, item := range b.requests {
		if id.owner == p.ID && now.Before(item.delivery.ExpiresAt) {
			ownerRequests++
		}
	}
	if len(b.requests) >= bridgeMaxRequests || ownerRequests >= bridgeMaxOwnerRequests {
		return bridgeStatus{}, bridgeFailure("BRIDGE_BUSY", "too many bridge requests; retry after existing requests expire")
	}
	item := &bridgeRequest{
		input: input, source: p, targetCredential: device.CredentialID,
		delivery: bridgeDelivery{RequestID: input.RequestID, DeviceID: device.ID, SourceDeviceID: p.DeviceID,
			Type: input.Type, Share: input.Share, Head: input.Head, Tail: input.Tail, Range: input.Range,
			ExpiresAt: input.ExpiresAt},
	}
	b.requests[key] = item
	time.AfterFunc(input.ExpiresAt.Sub(now), func() {
		b.mu.Lock()
		b.expireResultLocked(item.result)
		b.notifyLocked()
		b.mu.Unlock()
	})
	time.AfterFunc(input.ExpiresAt.Sub(now)+bridgeReplayTime, func() {
		b.mu.Lock()
		delete(b.requests, key)
		b.mu.Unlock()
	})
	b.notifyLocked()
	return bridgePending(item), nil
}

func (b *localBridge) expireResultLocked(result *bridgeResult) {
	if result != nil && result.file != nil && result.readers == 0 {
		_ = result.file.Close()
		result.file = nil
		b.stored -= result.size
	}
}

func (b *localBridge) get(s *Server, w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	key := bridgeRequestKey{p.ID, r.PathValue("request")}
	ctx, cancel := context.WithTimeout(r.Context(), bridgePollTime)
	defer cancel()
	for {
		b.mu.Lock()
		item := b.requests[key]
		if item == nil || item.source.CredentialID != p.CredentialID {
			b.mu.Unlock()
			return registry.ErrNotFound
		}
		if !time.Now().Before(item.delivery.ExpiresAt) {
			b.mu.Unlock()
			return bridgeExpired()
		}
		if result := item.result; result != nil {
			result.readers++
			b.mu.Unlock()
			defer func() {
				b.mu.Lock()
				result.readers--
				if !time.Now().Before(item.delivery.ExpiresAt) {
					b.expireResultLocked(result)
				}
				b.mu.Unlock()
			}()
			if err := bridgeCurrentPrincipal(s, r, p); err != nil {
				return err
			}
			return bridgeWriteResult(w, item.delivery, result)
		}
		changed := b.changed
		status := bridgePending(item)
		b.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			if r.Context().Err() != nil {
				return nil
			}
			return write(w, http.StatusAccepted, status)
		}
	}
}

func bridgeWriteResult(w http.ResponseWriter, delivery bridgeDelivery, result *bridgeResult) error {
	if result.err != nil {
		return result.err
	}
	if !time.Now().Before(delivery.ExpiresAt) {
		return bridgeExpired()
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(delivery.ExpiresAt); err == nil {
		defer controller.SetWriteDeadline(time.Time{})
	}
	contentType := "application/octet-stream"
	if delivery.Type == "clipboard_png" {
		contentType = "image/png"
	}
	w.Header().Set("X-Sandbox-Bridge-Device-ID", delivery.DeviceID)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("Content-Length", strconv.FormatInt(result.size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, io.NewSectionReader(result.file, 0, result.size))
	return nil
}

func (b *localBridge) put(s *Server, w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if p.DeviceID == "" {
		return auth.ErrForbidden
	}
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	key := bridgeRequestKey{p.ID, r.PathValue("request")}
	b.mu.Lock()
	item := b.requests[key]
	switch {
	case item == nil || item.delivery.DeviceID != p.DeviceID || item.targetCredential != p.CredentialID:
		b.mu.Unlock()
		return registry.ErrNotFound
	case !time.Now().Before(item.delivery.ExpiresAt):
		b.mu.Unlock()
		return bridgeExpired()
	case item.redeliverAt.IsZero():
		b.mu.Unlock()
		return registry.ErrConflict
	case item.result != nil:
		b.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return nil
	case item.uploading:
		b.mu.Unlock()
		return bridgeFailure("BRIDGE_BUSY", "the selected device is still uploading the result")
	}
	item.uploading = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		item.uploading = false
		b.notifyLocked()
		b.mu.Unlock()
	}()

	select {
	case b.uploads <- struct{}{}:
		defer func() { <-b.uploads }()
	default:
		return bridgeFailure("BRIDGE_BUSY", "too many active result uploads")
	}
	if err := s.CheckAccessPrincipal(r.Context(), item.source, ""); err != nil {
		return err
	}
	result, err := bridgeReadResult(s.Config.StateDir, w, r, item.delivery)
	if err != nil {
		return err
	}
	defer func() {
		if result.file != nil {
			_ = result.file.Close()
		}
	}()
	if err := bridgeCurrentPrincipal(s, r, p); err != nil {
		return err
	}
	if err := s.CheckAccessPrincipal(r.Context(), item.source, ""); err != nil {
		return err
	}
	b.mu.Lock()
	if !time.Now().Before(item.delivery.ExpiresAt) {
		b.mu.Unlock()
		return bridgeExpired()
	}
	if b.stored+result.size > bridgeMaxStored {
		b.mu.Unlock()
		return bridgeFailure("BRIDGE_BUSY", "temporary bridge result capacity is exhausted")
	}
	item.result = &bridgeResult{err: result.err, file: result.file, size: result.size}
	b.stored += result.size
	result.file = nil
	b.notifyLocked()
	b.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func bridgeReadResult(stateDir string, w http.ResponseWriter, r *http.Request, delivery bridgeDelivery) (bridgeResult, error) {
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(delivery.ExpiresAt); err == nil {
		defer controller.SetReadDeadline(time.Time{})
	}
	if code := r.Header.Get("X-Sandbox-Bridge-Error"); code != "" {
		message, ok := bridgeClientErrors[code]
		if !ok {
			return bridgeResult{}, registry.ErrInvalid
		}
		if n, err := io.Copy(io.Discard, io.LimitReader(r.Body, 1)); n != 0 || err != nil {
			return bridgeResult{}, registry.ErrInvalid
		}
		return bridgeResult{err: bridgeFailure(code, message)}, nil
	}
	limit := int64(bridgeMaxResult)
	switch delivery.Type {
	case "clipboard_png":
		limit = bridgeMaxClipboard
	case "file_list":
		limit = bridgeMaxShareList
	}
	if r.ContentLength > limit {
		return bridgeResult{}, bridgeFailure("BRIDGE_RESULT_TOO_LARGE", bridgeClientErrors["BRIDGE_RESULT_TOO_LARGE"])
	}
	file, err := os.CreateTemp(stateDir, ".bridge-result-")
	if err != nil {
		return bridgeResult{}, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = file.Close()
		}
	}()
	// Keep the spool reachable only through its open descriptor, including after an abrupt exit.
	if err := os.Remove(file.Name()); err != nil {
		return bridgeResult{}, err
	}
	size, err := io.Copy(file, http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			return bridgeResult{}, bridgeFailure("BRIDGE_RESULT_TOO_LARGE", bridgeClientErrors["BRIDGE_RESULT_TOO_LARGE"])
		}
		if !time.Now().Before(delivery.ExpiresAt) {
			return bridgeResult{}, bridgeExpired()
		}
		return bridgeResult{}, fmt.Errorf("%w: incomplete bridge result", registry.ErrInvalid)
	}
	switch delivery.Type {
	case "clipboard_png":
		config, err := png.DecodeConfig(io.NewSectionReader(file, 0, size))
		if err != nil || config.Height < 1 || config.Width > 16_000_000/config.Height {
			return bridgeResult{}, fmt.Errorf("%w: clipboard result must be PNG of at most 16 million pixels", registry.ErrInvalid)
		}
	case "file_list":
		decoder := json.NewDecoder(io.NewSectionReader(file, 0, size))
		var names []string
		if err := decoder.Decode(&names); err != nil || names == nil || decoder.Decode(new(any)) != io.EOF {
			return bridgeResult{}, fmt.Errorf("%w: invalid list of local share names", registry.ErrInvalid)
		}
		for _, name := range names {
			if !bridgeSharePattern.MatchString(name) {
				return bridgeResult{}, fmt.Errorf("%w: invalid local share name", registry.ErrInvalid)
			}
		}
	}
	keep = true
	return bridgeResult{file: file, size: size}, nil
}
