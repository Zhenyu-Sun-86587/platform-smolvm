package platformapi

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

const (
	desktopGuestCommand  = "/usr/local/libexec/sandbox-desktop"
	computerVNCGuestPort = 5900
)

//go:embed desktop-start.sh
var desktopStart string

var computerIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type computerIdentity struct {
	BindingGeneration int64 `json:"binding_generation"`
	ExecutionEpoch    int64 `json:"execution_epoch"`
	DisplayGeneration int64 `json:"display_generation"`
}

type computerDisplay struct {
	computerIdentity
	Width  int  `json:"width"`
	Height int  `json:"height"`
	Held   bool `json:"held"`
}

type computerPoint struct {
	X int `json:"x"`
	Y int `json:"y"`
}

type computerRect struct {
	computerPoint
	Width  int `json:"width"`
	Height int `json:"height"`
}

type computerScreenshotOptions struct {
	Format string        `json:"format,omitempty"`
	Scale  *float64      `json:"scale,omitempty"`
	Crop   *computerRect `json:"crop,omitempty"`
}

func (opts computerScreenshotOptions) valid() bool {
	switch opts.Format {
	case "", "png", "jpeg", "webp":
	default:
		return false
	}
	if opts.Scale != nil && (math.IsNaN(*opts.Scale) || *opts.Scale < 0.01 || *opts.Scale > 2) {
		return false
	}
	return opts.Crop == nil || opts.Crop.X >= 0 && opts.Crop.Y >= 0 && opts.Crop.Width > 0 && opts.Crop.Height > 0
}

type computerScreenshotBlob struct {
	ID   string `json:"blob_id,omitempty"`
	Size int    `json:"blob_size,omitempty"`
}

type computerScreenshot struct {
	computerIdentity
	Data      string `json:"data"`
	Format    string `json:"format"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Transform struct {
		computerRect
		SourceWidth  int `json:"source_width"`
		SourceHeight int `json:"source_height"`
	} `json:"transform"`
}

type computerApp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Icon string `json:"icon,omitempty"`
}

// Keep each launcher ID intact: the guest uses it to start the application.
func curateComputerApps(apps []computerApp) []computerApp {
	groups := []struct {
		name string
		ids  []string
	}{
		{"Browser", []string{"browser", "sandbox-browser", "firefox-esr", "firefox", "chromium", "chromium-browser", "google-chrome", "org.mozilla.firefox", "debian-x-www-browser", "xfce4-web-browser", "org.gnome.epiphany", "netsurf-gtk", "netsurf", "midori"}},
		{"Terminal", []string{"terminal", "sandbox-terminal", "xfce4-terminal", "org.xfce.terminal", "xterm", "org.gnome.terminal", "debian-x-terminal-emulator", "org.xfce.terminalemulator"}},
		{"Files", []string{"files", "sandbox-files", "thunar", "org.xfce.thunar", "org.gnome.nautilus", "pcmanfm"}},
	}
	var visible []computerApp
	for _, app := range apps {
		id := strings.TrimSuffix(strings.ToLower(app.ID), ".desktop")
		name := strings.ToLower(app.Name)
		switch id {
		case "uxterm", "vim", "openbox", "openbox-config", "obconf", "thunar-bulk-rename", "thunar-settings", "org.xfce.thunar-bulk-rename", "org.xfce.thunar-settings", "x11vnc":
			continue
		}
		if strings.HasPrefix(id, "display-im6") || strings.HasPrefix(id, "imagemagick") || strings.HasPrefix(name, "imagemagick") || strings.HasPrefix(name, "x11vnc") {
			continue
		}
		visible = append(visible, app)
	}
	sort.Slice(visible, func(i, j int) bool {
		a, b := strings.ToLower(visible[i].Name), strings.ToLower(visible[j].Name)
		if a == b {
			return visible[i].ID < visible[j].ID
		}
		return a < b
	})
	out := make([]computerApp, 0, len(visible))
	for _, group := range groups {
		best, rank := -1, len(group.ids)+1
		for i, app := range visible {
			if strings.EqualFold(app.Name, group.name) {
				best = i
				break
			}
			id := strings.TrimSuffix(strings.ToLower(app.ID), ".desktop")
			if pos := slices.Index(group.ids, id); pos >= 0 && pos < rank {
				best, rank = i, pos
			}
		}
		if best >= 0 {
			app := visible[best]
			app.Name = group.name
			out = append(out, app)
			visible = append(visible[:best], visible[best+1:]...)
		}
	}
	return append(out, visible...)
}

type computerDropTarget struct {
	Directory string `json:"directory,omitempty"`
	Home      string `json:"home"`
}

type computerError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type guestDisplay struct {
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	Held       bool   `json:"held"`
}

type desktopGuestReply struct {
	EnvironmentLaunch   bool                  `json:"environment_launch,omitempty"`
	EnvironmentRevision *environment.Revision `json:"environment_revision,omitempty"`
	computerDropTarget
	Display         guestDisplay        `json:"display"`
	Screenshot      *computerScreenshot `json:"screenshot,omitempty"`
	ScreenshotError *computerError      `json:"screenshot_error,omitempty"`
	Error           *computerError      `json:"error,omitempty"`
	Cursor          *computerPoint      `json:"cursor,omitempty"`
	Items           []computerApp       `json:"items,omitempty"`
	Chunk           string              `json:"chunk,omitempty"`
}

func (s *Server) computerRoutes() {
	const base = "/v1/machines/{machine}/computer"
	s.route("GET "+base+"/display", s.readComputerDisplay)
	s.route("GET "+base+"/apps", s.listComputerApps)
	s.route("GET /v1/machines/{machine}/desktop/apps", s.listComputerApps)
	s.route("GET "+base+"/drop-target", s.readComputerDropTarget)
	s.route("POST "+base+"/screenshot", s.captureComputerScreenshot)
	s.route("POST "+base+"/actions", s.dispatchComputerAction)
	s.route("GET "+base+"/actions/{action}", s.readComputerAction)
	s.route("POST /v1/desktop-sessions/{session}/renew", s.renewDesktopSession)
	s.route("POST /v1/desktop-sessions/{session}/display", s.resizeComputerViewer)
	s.route("POST /v1/desktop-sessions/{session}/apps", s.launchComputerViewerApp)
}

func (s *Server) checkComputerCredential(ctx context.Context, p auth.Principal, machine string) error {
	if err := p.Authorize(auth.ActionTunnel, machine); err != nil {
		return err
	}
	var active bool
	if err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credentials c
		JOIN principals p ON p.id=c.principal_id WHERE c.id=? AND p.id=? AND p.disabled=0
		AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at>?))`,
		p.CredentialID, p.ID, time.Now().UnixMilli()).Scan(&active); err != nil {
		return err
	}
	if !active {
		return auth.ErrUnauthenticated
	}
	return nil
}

func (s *Server) desktopProfile(ctx context.Context, machine string) (string, error) {
	var profile string
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(json_extract(t.spec_json,'$.desktop_profile'),'')
		FROM machines m JOIN templates t ON t.id=m.template_id WHERE m.id=? AND m.deleted_at IS NULL`, machine).Scan(&profile)
	return profile, err
}

func (s *Server) computerBinding(ctx context.Context, machine string) (registry.Binding, error) {
	profile, err := s.desktopProfile(ctx, machine)
	if err != nil {
		return registry.Binding{}, err
	}
	if profile != templates.DesktopComputerUse {
		return registry.Binding{}, &lifecycle.Failure{Code: "CAPABILITY_UNSUPPORTED", Message: "Computer Use requires the System computer-use-v1 profile"}
	}
	m, err := s.DB.GetMachine(ctx, machine)
	if err != nil {
		return registry.Binding{}, err
	}
	if m.CurrentBinding == nil {
		return registry.Binding{}, registry.ErrPowerState
	}
	return *m.CurrentBinding, nil
}

func (s *Server) accessComputer(r *http.Request, p auth.Principal, machine string, session *desktopSession) (registry.Binding, func(), error) {
	ctx := r.Context()
	if err := s.checkComputerCredential(ctx, p, machine); err != nil {
		return registry.Binding{}, nil, err
	}
	initial, err := s.computerBinding(ctx, machine)
	if err != nil {
		return registry.Binding{}, nil, err
	}
	if initial.PowerState == registry.PowerStopped {
		return registry.Binding{}, nil, &lifecycle.Failure{Code: "DESKTOP_STOPPED", Message: "Start the machine before accessing its desktop"}
	}
	check := func(ctx context.Context) error {
		if session != nil {
			return s.verifyDesktop(ctx, session.ID, p)
		}
		return s.checkComputerCredential(ctx, p, machine)
	}
	binding, release, err := s.AccessAt(ctx, p, machine, lifecycle.AccessEndpoint{Trigger: "api_access", Revision: 1, Reauthorize: check})
	if err != nil {
		return binding, nil, err
	}
	if err := check(ctx); err != nil {
		release()
		return binding, nil, err
	}
	if initial.ID != binding.ID || initial.Generation != binding.Generation ||
		session != nil && (binding.ID != session.BindingID || binding.ExecutionEpoch != session.Epoch) {
		release()
		return binding, nil, registry.ErrGeneration
	}
	return binding, release, nil
}

func (s *Server) callDesktopGuest(ctx context.Context, binding registry.Binding, method string, payload any) (desktopGuestReply, error) {
	var reply desktopGuestReply
	adapter, err := s.ForBinding(binding)
	if err != nil {
		return reply, err
	}
	control, ok := adapter.(rt.NativeGuestControl)
	if !ok || binding.ExecutionEpoch < 1 {
		return reply, rt.ErrUnsupported
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return reply, err
	}
	result, err := control.GuestExec(ctx, binding.ExecutionRef(), rt.ExecRequest{
		Command: []string{"/bin/sh", "-c", desktopStart, "desktop", desktopGuestCommand, method},
		Stdin:   string(raw), TimeoutSeconds: 45,
	})
	if err != nil {
		return reply, err
	}
	if result.ExitCode != 0 || json.Unmarshal([]byte(result.Stdout), &reply) != nil {
		return reply, &lifecycle.Failure{Code: "DESKTOP_NOT_READY", Message: "The Guest desktop helper did not return a valid result"}
	}
	if method != "screenshot-chunk" && reply.Screenshot != nil && reply.Screenshot.Data == "" {
		var ref struct {
			Screenshot computerScreenshotBlob `json:"screenshot"`
		}
		if err := json.Unmarshal([]byte(result.Stdout), &ref); err != nil {
			return reply, err
		}
		if err := s.readDesktopScreenshotBlob(ctx, binding, reply.Screenshot, ref.Screenshot); err != nil {
			reply.Screenshot = nil
			reply.ScreenshotError = &computerError{Code: "SCREENSHOT_UNAVAILABLE", Message: "The Guest screenshot could not be read completely"}
		}
	}
	return reply, nil
}

func (s *Server) readDesktopScreenshotBlob(ctx context.Context, binding registry.Binding, screenshot *computerScreenshot, blob computerScreenshotBlob) error {
	const maxChunk = 384 << 10
	if !computerIdentifier.MatchString(blob.ID) || blob.Size <= maxChunk || blob.Size > 10<<20 {
		return registry.ErrInvalid
	}
	content := make([]byte, 0, blob.Size)
	for len(content) < blob.Size {
		part, err := s.callDesktopGuest(ctx, binding, "screenshot-chunk", struct {
			ID     string `json:"id"`
			Offset int    `json:"offset"`
		}{blob.ID, len(content)})
		if err != nil {
			return err
		}
		if part.Error != nil {
			return desktopGuestError(part.Error)
		}
		chunk, err := base64.StdEncoding.DecodeString(part.Chunk)
		if err != nil || len(chunk) != min(maxChunk, blob.Size-len(content)) {
			return registry.ErrInvalid
		}
		content = append(content, chunk...)
	}
	screenshot.Data = base64.StdEncoding.EncodeToString(content)
	return nil
}

func desktopGuestError(err *computerError) error {
	if err.Code == "INVALID_ARGUMENT" {
		return errors.Join(registry.ErrInvalid, errors.New(err.Message))
	}
	return &lifecycle.Failure{Code: err.Code, Message: err.Message}
}

func activeComputerViewer(ctx context.Context, db desktopReader, binding registry.Binding) (string, error) {
	var viewer string
	err := db.QueryRowContext(ctx, `SELECT d.id FROM desktop_sessions d JOIN leases l ON l.id=d.lease_id
		JOIN credentials c ON c.id=d.credential_id AND c.principal_id=l.principal_id
		JOIN principals p ON p.id=c.principal_id JOIN meta ctl ON ctl.id=1 AND ctl.control_epoch=d.control_epoch
		JOIN services v ON v.id=d.service_id AND v.revision=d.service_revision AND v.enabled=1
		WHERE d.binding_id=? AND d.execution_epoch=? AND l.state='active' AND l.expires_at>?
		AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at>?) AND p.disabled=0 AND ctl.maintenance=0
		ORDER BY d.created_at DESC,d.id LIMIT 1`, binding.ID, binding.ExecutionEpoch, time.Now().UnixMilli(), time.Now().UnixMilli()).Scan(&viewer)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return viewer, err
}

func (s *Server) publishComputerDisplay(ctx context.Context, binding registry.Binding, guest guestDisplay) (computerDisplay, string, error) {
	display := computerDisplay{
		computerIdentity: computerIdentity{BindingGeneration: binding.Generation, ExecutionEpoch: binding.ExecutionEpoch},
		Width:            guest.Width, Height: guest.Height, Held: guest.Held,
	}
	if !computerIdentifier.MatchString(guest.ID) || guest.Generation < 1 || guest.Width < 1 || guest.Width > 5120 ||
		guest.Height < 1 || guest.Height > 2880 {
		return display, "", &lifecycle.Failure{Code: "DESKTOP_NOT_READY", Message: "The Guest returned an invalid display"}
	}
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return display, "", err
	}
	defer tx.Rollback()
	var current bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines m JOIN runtime_bindings b ON b.id=m.current_binding_id
		WHERE m.id=? AND m.deleted_at IS NULL AND b.id=? AND b.generation=? AND b.execution_epoch=? AND b.incarnation_id=?)`,
		binding.MachineID, binding.ID, binding.Generation, binding.ExecutionEpoch, binding.IncarnationID).Scan(&current); err != nil {
		return display, "", err
	}
	if !current {
		return display, "", registry.ErrGeneration
	}
	viewer, err := activeComputerViewer(ctx, tx, binding)
	if err != nil {
		return display, "", err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO computer_display_revisions
		(machine_id,binding_id,incarnation_id,execution_epoch,guest_display_id,guest_generation,viewer_session,revision) VALUES(?,?,?,?,?,?,?,1)
		ON CONFLICT(machine_id) DO UPDATE SET binding_id=excluded.binding_id,incarnation_id=excluded.incarnation_id,
		execution_epoch=excluded.execution_epoch,guest_display_id=excluded.guest_display_id,guest_generation=excluded.guest_generation,
		viewer_session=excluded.viewer_session,revision=computer_display_revisions.revision+(
			computer_display_revisions.binding_id!=excluded.binding_id OR
			computer_display_revisions.incarnation_id!=excluded.incarnation_id OR
			computer_display_revisions.execution_epoch!=excluded.execution_epoch OR
			computer_display_revisions.guest_display_id!=excluded.guest_display_id OR
			computer_display_revisions.guest_generation!=excluded.guest_generation OR
			computer_display_revisions.viewer_session!=excluded.viewer_session)
		RETURNING revision`, binding.MachineID, binding.ID, binding.IncarnationID, binding.ExecutionEpoch, guest.ID, guest.Generation, viewer).Scan(&display.DisplayGeneration)
	if err != nil {
		return display, "", err
	}
	return display, viewer, tx.Commit()
}

func (s *Server) computerRead(w http.ResponseWriter, r *http.Request, p auth.Principal, method string, payload any) error {
	machine := r.PathValue("machine")
	unlock, err := s.lockLeaseDelivery(r.Context(), "computer:"+machine)
	if err != nil {
		return err
	}
	defer unlock()
	binding, release, err := s.accessComputer(r, p, machine, nil)
	if err != nil {
		return err
	}
	defer release()
	reply, err := s.callDesktopGuest(r.Context(), binding, method, payload)
	if err != nil {
		return err
	}
	if err := s.checkComputerCredential(r.Context(), p, machine); err != nil {
		return err
	}
	if reply.Error != nil {
		return desktopGuestError(reply.Error)
	}
	if reply.ScreenshotError != nil {
		return desktopGuestError(reply.ScreenshotError)
	}
	switch method {
	case "apps":
		reply.Items = curateComputerApps(reply.Items)
		return write(w, http.StatusOK, map[string]any{"items": reply.Items})
	case "drop-target":
		if !strings.HasPrefix(reply.Home, "/") || reply.Directory != "" && !strings.HasPrefix(reply.Directory, "/") {
			return &lifecycle.Failure{Code: "DESKTOP_NOT_READY", Message: "The Guest did not identify a desktop home"}
		}
		return write(w, http.StatusOK, reply.computerDropTarget)
	}
	display, _, err := s.publishComputerDisplay(r.Context(), binding, reply.Display)
	if err != nil {
		return err
	}
	if method == "screenshot" {
		if reply.Screenshot == nil || reply.Screenshot.Data == "" {
			return &lifecycle.Failure{Code: "SCREENSHOT_UNAVAILABLE", Message: "The Guest did not return a screenshot"}
		}
		reply.Screenshot.computerIdentity = display.computerIdentity
		return write(w, http.StatusOK, reply.Screenshot)
	}
	return write(w, http.StatusOK, display)
}

func (s *Server) readComputerDisplay(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	return s.computerRead(w, r, p, "display", struct{}{})
}

func (s *Server) listComputerApps(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	return s.computerRead(w, r, p, "apps", struct{}{})
}

func (s *Server) readComputerDropTarget(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	return s.computerRead(w, r, p, "drop-target", struct{}{})
}

func (s *Server) captureComputerScreenshot(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var opts computerScreenshotOptions
	if err := decode(r, &opts); err != nil {
		return err
	}
	if !opts.valid() {
		return registry.ErrInvalid
	}
	return s.computerRead(w, r, p, "screenshot", opts)
}

func (s *Server) checkComputerControl(r *http.Request) error {
	control, err := s.DB.Control(r.Context())
	if err != nil {
		return err
	}
	if control.Maintenance {
		return registry.ErrMaintenance
	}
	if epoch := r.Header.Get("If-Control-Epoch"); epoch != "" && epoch != control.ControlEpoch {
		return registry.ErrControlEpoch
	}
	return nil
}

func decodeComputerAction(r *http.Request, value any) error {
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(nil, r.Body, 64<<10)
	err := decode(r, value)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) || errors.Is(err, io.ErrUnexpectedEOF) {
		return registry.ErrInvalid
	}
	return err
}
