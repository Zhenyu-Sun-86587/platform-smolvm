package platformapi

import (
	"net/http"

	"github.com/coder/websocket"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

type bridgeBrowserSession struct {
	ready chan *websocket.Conn
	done  chan struct{}
}

func (s *Server) attachDeviceBrowser(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if p.DeviceID == "" {
		return auth.ErrForbidden
	}
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	bridge := s.bridge
	key := bridgeRequestKey{owner: p.ID, id: r.PathValue("request")}
	bridge.mu.Lock()
	item := bridge.requests[key]
	if item == nil || item.browser == nil {
		bridge.mu.Unlock()
		return registry.ErrNotFound
	}
	if item.delivery.DeviceID != p.DeviceID || item.targetCredential != p.CredentialID {
		bridge.mu.Unlock()
		return auth.ErrForbidden
	}
	if item.uploading || item.result != nil {
		bridge.mu.Unlock()
		return registry.ErrConflict
	}
	item.uploading = true
	bridge.mu.Unlock()

	if err := bridge.checkRequest(r.Context(), s, item); err != nil {
		return err
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return nil
	}
	defer conn.CloseNow()
	select {
	case item.browser.ready <- conn:
	case <-item.browser.done:
		return nil
	case <-r.Context().Done():
		return nil
	}
	select {
	case <-item.browser.done:
	case <-r.Context().Done():
	}
	return nil
}
