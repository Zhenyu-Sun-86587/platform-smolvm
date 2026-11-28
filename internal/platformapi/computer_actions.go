package platformapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

const maxComputerActionDuration = 60 * time.Second

type computerAction struct {
	Type       string          `json:"type"`
	X          *int            `json:"x,omitempty"`
	Y          *int            `json:"y,omitempty"`
	ToX        *int            `json:"to_x,omitempty"`
	ToY        *int            `json:"to_y,omitempty"`
	Path       []computerPoint `json:"path,omitempty"`
	Button     string          `json:"button,omitempty"`
	Count      int             `json:"count,omitempty"`
	Direction  string          `json:"direction,omitempty"`
	Amount     int             `json:"amount,omitempty"`
	Text       string          `json:"text,omitempty"`
	Key        string          `json:"key,omitempty"`
	Modifiers  []string        `json:"modifiers,omitempty"`
	DurationMS *int            `json:"duration_ms,omitempty"`
	Width      int             `json:"width,omitempty"`
	Height     int             `json:"height,omitempty"`
	ID         string          `json:"id,omitempty"`
}

func (a computerAction) valid() bool {
	if (a.X == nil) != (a.Y == nil) || (a.ToX == nil) != (a.ToY == nil) ||
		len(a.Path) > 128 || len(a.Modifiers) > 4 || len(a.Text) > 16384 || strings.ContainsRune(a.Text, 0) ||
		len(a.Key) > 128 || a.Count < 0 || a.Count > 3 || a.Amount < 0 || a.Amount > 100 ||
		a.DurationMS != nil && (*a.DurationMS < 0 || *a.DurationMS > 10000) {
		return false
	}
	switch a.Type {
	case "up", "down", "scroll", "cursor", "release":
		return true
	case "move", "click":
		return a.X != nil
	case "drag":
		return a.X != nil && (a.ToX != nil || len(a.Path) != 0)
	case "key":
		return a.Key != ""
	case "type":
		return a.Text != ""
	case "wait":
		return a.DurationMS != nil
	case "hold":
		return (a.Width == 0 || a.Width >= 320 && a.Width <= 5120) &&
			(a.Height == 0 || a.Height >= 200 && a.Height <= 2880)
	case "launch":
		return computerIdentifier.MatchString(a.ID)
	default:
		return false
	}
}

type computerActionRequest struct {
	computerIdentity
	ID         string                     `json:"action_id"`
	Action     computerAction             `json:"action"`
	Screenshot *computerScreenshotOptions `json:"screenshot,omitempty"`
	DelayMS    int                        `json:"delay_ms,omitempty"`
}

type computerReceipt struct {
	computerIdentity
	EnvironmentRevision *environment.Revision `json:"environment_revision,omitempty"`
	ID                  string                `json:"action_id"`
	Status              string                `json:"status"`
	Error               *computerError        `json:"error,omitempty"`
	Screenshot          *computerScreenshot   `json:"screenshot,omitempty"`
	ScreenshotError     *computerError        `json:"screenshot_error,omitempty"`
	Cursor              *computerPoint        `json:"cursor,omitempty"`
	Display             *computerDisplay      `json:"display,omitempty"`
}

func (rec *computerReceipt) failed(code, message string) {
	rec.Status = "failed"
	rec.Error = &computerError{Code: code, Message: message}
}

func (rec *computerReceipt) unknown() {
	rec.Status = "unknown"
	rec.Error = &computerError{Code: "OUTCOME_UNKNOWN", Message: "The input may have reached the desktop. Inspect the screen before sending another action."}
}

func (s *Server) computerReceipt(ctx context.Context, machine, principal, id, expectedHash string) (computerReceipt, error) {
	var receipt computerReceipt
	var hash, raw string
	var settleAfter int64
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT request_hash,receipt_json,settle_after FROM computer_action_receipts
		WHERE machine_id=? AND principal_id=? AND action_id=?`, machine, principal, id).Scan(&hash, &raw, &settleAfter)
	if err != nil {
		return receipt, err
	}
	if expectedHash != "" && hash != expectedHash {
		return receipt, registry.ErrIdempotency
	}
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		return receipt, err
	}
	if receipt.Status == "sent" && time.Now().UnixMilli() >= settleAfter {
		receipt.unknown()
	}
	return receipt, nil
}

func (s *Server) readComputerAction(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine, id := r.PathValue("machine"), r.PathValue("action")
	if err := s.checkComputerCredential(r.Context(), p, machine); err != nil {
		return err
	}
	if !computerIdentifier.MatchString(id) {
		return registry.ErrInvalid
	}
	receipt, err := s.computerReceipt(r.Context(), machine, p.ID, id, "")
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, receipt)
}

func (s *Server) dispatchComputerAction(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	ctx := r.Context()
	machine := r.PathValue("machine")
	if err := s.checkComputerCredential(ctx, p, machine); err != nil {
		return err
	}
	var req computerActionRequest
	if err := decodeComputerAction(r, &req); err != nil {
		return err
	}
	if !computerIdentifier.MatchString(req.ID) || req.BindingGeneration < 1 || req.ExecutionEpoch < 1 ||
		req.DisplayGeneration < 1 || req.DelayMS < 0 || req.DelayMS > 10000 ||
		req.Screenshot != nil && !req.Screenshot.valid() || !req.Action.valid() {
		return registry.ErrInvalid
	}

	hash := sha256.Sum256(lifecycle.JSON(req))
	requestHash := hex.EncodeToString(hash[:])
	replay := func() (bool, error) {
		receipt, err := s.computerReceipt(ctx, machine, p.ID, req.ID, requestHash)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return true, err
		}
		return true, write(w, http.StatusOK, receipt)
	}
	if found, err := replay(); found || err != nil {
		return err
	}
	if err := s.checkComputerControl(r); err != nil {
		return err
	}
	unlock, err := s.lockLeaseDelivery(ctx, "computer:"+machine)
	if err != nil {
		return err
	}
	defer unlock()
	if found, err := replay(); found || err != nil {
		return err
	}
	binding, release, err := s.accessComputer(r, p, machine, nil)
	if err != nil {
		return err
	}
	defer release()

	initial, err := s.callDesktopGuest(ctx, binding, "display", struct{}{})
	if err != nil {
		return err
	}
	if initial.Error != nil {
		return desktopGuestError(initial.Error)
	}
	display, viewer, err := s.publishComputerDisplay(ctx, binding, initial.Display)
	if err != nil {
		return err
	}
	receipt := computerReceipt{computerIdentity: req.computerIdentity, ID: req.ID, Status: "sent"}
	switch {
	case req.computerIdentity != display.computerIdentity:
		receipt.failed("DISPLAY_GENERATION_CHANGED", "The execution or display generation changed. Read the current display before sending more input.")
	case viewer != "" && req.Action.Type != "cursor" && req.Action.Type != "wait":
		receipt.failed("DESKTOP_VIEWER_ACTIVE", "The active viewer has control of this display.")
	}
	var prepared *desktopEnvironment
	if req.Action.Type == "launch" && receipt.Status == "sent" {
		prepared, err = s.desktopLaunchEnvironment(ctx, binding, initial.EnvironmentLaunch)
		if err != nil {
			return err
		}
	}
	if err := s.checkComputerCredential(ctx, p, machine); err != nil {
		return err
	}
	if err := s.checkComputerControl(r); err != nil {
		return err
	}
	_, err = s.DB.DB().ExecContext(ctx, `INSERT INTO computer_action_receipts(machine_id,principal_id,action_id,request_hash,receipt_json,settle_after)
		VALUES(?,?,?,?,?,?)`, machine, p.ID, req.ID, requestHash, string(lifecycle.JSON(receipt)), time.Now().Add(maxComputerActionDuration).UnixMilli())
	if err != nil {
		return err
	}
	if receipt.Status == "failed" {
		return write(w, http.StatusOK, receipt)
	}

	// Once the receipt says sent, finish this one delivery even if HTTP drops.
	// A platform restart leaves the durable original available as unknown.
	delivery, cancel := context.WithTimeout(context.WithoutCancel(ctx), maxComputerActionDuration)
	defer cancel()
	outcome, err := s.callDesktopGuest(delivery, binding, "action", struct {
		Expected    guestDisplay               `json:"expected"`
		Action      computerAction             `json:"action"`
		Screenshot  *computerScreenshotOptions `json:"screenshot,omitempty"`
		DelayMS     int                        `json:"delay_ms,omitempty"`
		Environment *desktopEnvironment        `json:"environment,omitempty"`
	}{initial.Display, req.Action, req.Screenshot, req.DelayMS, prepared})
	switch {
	case err != nil:
		receipt.unknown()
	case outcome.Error != nil:
		if outcome.Error.Code == "DESKTOP_COMMAND_UNCERTAIN" {
			receipt.unknown()
		} else {
			receipt.failed(outcome.Error.Code, outcome.Error.Message)
		}
	case !desktopEnvironmentConfirmed(prepared, outcome.EnvironmentRevision):
		receipt.unknown()
	default:
		receipt.Status = "completed"
		if prepared != nil {
			receipt.EnvironmentRevision = outcome.EnvironmentRevision
		}
		receipt.Cursor = outcome.Cursor
		receipt.ScreenshotError = outcome.ScreenshotError
		observed, _, err := s.publishComputerDisplay(delivery, binding, outcome.Display)
		if err == nil {
			receipt.Display = &observed
			receipt.Screenshot = outcome.Screenshot
			if receipt.Screenshot != nil {
				receipt.Screenshot.computerIdentity = observed.computerIdentity
			}
		} else if req.Screenshot != nil {
			receipt.ScreenshotError = &computerError{Code: "SCREENSHOT_UNAVAILABLE", Message: "The input completed, but the display changed before publication"}
		}
	}
	persist, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finish()
	if _, err := s.DB.DB().ExecContext(persist, "UPDATE computer_action_receipts SET receipt_json=? WHERE machine_id=? AND principal_id=? AND action_id=?",
		string(lifecycle.JSON(receipt)), machine, p.ID, req.ID); err != nil {
		return err
	}
	return write(w, http.StatusOK, receipt)
}
