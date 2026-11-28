package platformapi

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/registry"
)

func (s *Server) automationDevice(w http.ResponseWriter, r *http.Request, run automation.RunRecord) error {
	if s.bridge == nil {
		return bridgeFailure("BRIDGE_DISABLED", "Local device bridging is unavailable")
	}
	var input struct {
		Type  string `json:"type"`
		Share string `json:"share"`
	}
	if err := enrollmentJSON(w, r, &input, 4096); err != nil {
		return err
	}
	if input.Type != "file_read" && input.Type != "clipboard_png" {
		return registry.ErrInvalid
	}
	p, err := s.automationActor(r.Context(), run.PrincipalID, run.CredentialID, run.SourceDeviceID, run.MachineID)
	if err != nil {
		return err
	}
	if err := p.Authorize(auth.ActionTokens, ""); err != nil {
		return err
	}
	id, err := registry.NewID("br_")
	if err != nil {
		return err
	}
	request := bridgeInput{Type: input.Type, RequestID: id, Share: input.Share, ExpiresAt: time.Now().UTC().Add(20 * time.Second)}
	if err := bridgeValidate(request); err != nil {
		return err
	}
	devices, err := s.bridge.deviceViews(s, r, p)
	if err != nil {
		return err
	}
	key := bridgeRequestKey{owner: p.ID, id: id}
	if _, err := s.bridge.queue(key, request, p, devices); err != nil {
		return err
	}
	ctx, stop := context.WithDeadline(r.Context(), request.ExpiresAt)
	defer stop()
	b := s.bridge
	for {
		b.mu.Lock()
		item := b.requests[key]
		if item == nil {
			b.mu.Unlock()
			return bridgeExpired()
		}
		if result := item.result; result != nil {
			result.readers++
			b.mu.Unlock()
			defer func() {
				b.mu.Lock()
				defer b.mu.Unlock()
				result.readers--
				if !time.Now().Before(item.delivery.ExpiresAt) {
					b.expireResultLocked(result)
				}
			}()
			if result.err != nil {
				return result.err
			}
			if result.file == nil || !time.Now().Before(item.delivery.ExpiresAt) {
				return bridgeExpired()
			}
			if err := currentAutomationRun(ctx, s.DB.ReadDB(), run); err != nil {
				return err
			}
			if _, err := s.automationActor(ctx, run.PrincipalID, run.CredentialID, run.SourceDeviceID, run.MachineID); err != nil {
				return err
			}
			if result.size > 16<<20 {
				return bridgeFailure("BRIDGE_RESULT_TOO_LARGE", "Automation device result exceeds 16 MiB")
			}
			data, err := io.ReadAll(io.NewSectionReader(result.file, 0, result.size))
			if err != nil {
				return err
			}
			return write(w, http.StatusOK, map[string]string{"data": base64.StdEncoding.EncodeToString(data)})
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return bridgeExpired()
		}
	}
}
