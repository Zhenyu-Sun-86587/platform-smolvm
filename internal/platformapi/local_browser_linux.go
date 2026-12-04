package platformapi

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/localbrowser"
	"sandbox-platform/internal/registry"
)

func (s *Server) connectGuestBrowser(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext,
	verify guestVerifier, secret string, access guestBridgeAccess) error {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return registry.ErrInvalid
	}
	id, err := registry.NewID("br_")
	if err != nil {
		return err
	}
	input := bridgeInput{Device: r.PathValue("device"), Type: localbrowser.Capability, RequestID: id,
		ExpiresAt: time.Now().UTC().Add(bridgeMaxLifetime)}
	if input.Device == "" {
		return registry.ErrInvalid
	}
	if err := bridgeValidate(input); err != nil {
		return err
	}

	ctx := r.Context()
	bridge := s.bridge
	devices, err := bridge.devicesForOwner(ctx, s, access.caller.OwnerID)
	if err != nil {
		return err
	}
	owner := auth.Principal{ID: access.caller.OwnerID}
	key := bridgeRequestKey{owner: owner.ID, id: id}
	// Device polling and Guest delivery run on separate connections. The
	// shared fence verifies the registered execution without the Guest's FD.
	fence := func(current context.Context) error {
		if access.fenceSource != nil {
			if err := access.fenceSource(current); err != nil {
				return err
			}
		}
		return s.checkGuestBridgeExecution(current, peer, access.caller)
	}
	session := &bridgeBrowserSession{ready: make(chan *websocket.Conn), done: make(chan struct{})}
	bridge.mu.Lock()
	_, err = bridge.queueLocked(key, input, owner, access.source, devices, fence, func(item *bridgeRequest) error {
		_, release, err := s.Auth.BeginGuestCall(ctx, peer, secret, auth.GuestLocalBridge, peer.MachineID, bridgeMaxLifetime, 0,
			func(tx *sql.Tx, caller auth.GuestPrincipal) error {
				if caller != access.caller {
					return auth.ErrForbidden
				}
				return registry.AppendEvent(ctx, tx, "auth", peer.MachineID, "", map[string]string{
					"action": localbrowser.Capability, "grant_id": caller.GrantID, "device_id": item.delivery.DeviceID,
				}, true)
			})
		if err != nil {
			return err
		}
		item.browser, item.release = session, sync.OnceFunc(release)
		return nil
	})
	item := bridge.requests[key]
	bridge.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() {
		close(session.done)
		bridge.mu.Lock()
		delete(bridge.requests, key)
		bridge.notifyLocked()
		bridge.mu.Unlock()
		item.releaseRequest()
	}()
	call, cancel := watchGuestAuthority(ctx, func(current context.Context) error {
		if _, err := verify(r.WithContext(current)); err != nil {
			return err
		}
		if err := s.Auth.CheckGuestGrant(current, peer, secret, access.caller); err != nil {
			return err
		}
		return bridge.checkRequest(current, s, item)
	})
	defer cancel(nil)
	wait, stop := context.WithTimeout(call, 30*time.Second)
	defer stop()
	var device *websocket.Conn
	for device == nil {
		bridge.mu.Lock()
		changed, result := bridge.changed, item.result
		bridge.mu.Unlock()
		if result != nil {
			return result.err
		}
		select {
		case device = <-session.ready:
		case <-changed:
		case <-wait.Done():
			if cause := context.Cause(call); cause != nil {
				return cause
			}
			return bridgeFailure("BRIDGE_BROWSER_UNAVAILABLE", "the selected device did not open its dedicated Chrome session")
		}
	}
	guest, err := websocket.Accept(w, r, nil)
	if err != nil {
		return nil
	}
	localbrowser.Relay(call, guest, device)
	return nil
}
