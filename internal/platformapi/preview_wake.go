package platformapi

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

const previewWakingHeader = "X-Sandbox-Waking"

// isBrowserPreviewNavigation identifies top-level interactive browser page loads
// so API, curl, fetch, and WebSocket callers keep transparent inline wake behavior.
func isBrowserPreviewNavigation(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet {
		return false
	}
	if r.Header.Get("Authorization") != "" {
		return false
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	return r.Header.Get("Sec-Fetch-Mode") == "navigate" &&
		r.Header.Get("Sec-Fetch-Dest") == "document" &&
		strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

// serveBrowserPreviewWake returns a lightweight auto-reloading "Waking machine…"
// page for interactive browser navigations hitting a sleeping machine, while
// triggering the actual wake asynchronously in the background.
func (s *Server) serveBrowserPreviewWake(
	w http.ResponseWriter,
	r *http.Request,
	p auth.Principal,
	v service,
	settings ingressSettings,
	guard func(context.Context) error,
) bool {
	if !isBrowserPreviewNavigation(r) {
		return false
	}
	m, err := s.DB.GetMachine(r.Context(), v.MachineID)
	if err != nil || m.CurrentBinding == nil {
		return false
	}
	switch servicePower(m.CurrentBinding) {
	case registry.PowerStandby, registry.PowerHibernated, registry.PowerStopped:
	default:
		return false
	}

	if _, running := s.previewWakes.LoadOrStore(v.MachineID, struct{}{}); !running {
		rev := v.Revision
		serviceID := v.ID
		if v.Protocol == "" {
			rev = settings.Revision
			serviceID = ""
		}
		go func() {
			defer s.previewWakes.Delete(v.MachineID)
			wakeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, end, err := s.AccessAt(wakeCtx, p, v.MachineID, lifecycle.AccessEndpoint{
				Trigger:       "service_access",
				Revision:      rev,
				ServiceID:     serviceID,
				Reauthorize:   guard,
				PublicIngress: v.publicHTTPS,
			})
			if err == nil && end != nil {
				end()
			}
		}()
	}

	label := strings.TrimSpace(m.Name)
	if label == "" {
		label = m.ID
	}
	escaped := html.EscapeString(label)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "1")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
	w.Header().Set(gateway.ForwardingHeader, "not_started")
	w.Header().Set(previewWakingHeader, "true")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="1">
<title>Waking %s…</title>
<style>
:root{color-scheme:light dark;font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif}
body{margin:0;min-height:100vh;display:grid;place-items:center;background:#0f172a;color:#e2e8f0}
@media (prefers-color-scheme:light){body{background:#f8fafc;color:#0f172a}}
.card{text-align:center;padding:2rem 2.5rem;border-radius:14px;border:1px solid rgba(148,163,184,.25);max-width:420px}
.spinner{width:28px;height:28px;margin:0 auto 1rem;border:3px solid rgba(148,163,184,.3);border-top-color:#38bdf8;border-radius:50%%;animation:s .8s linear infinite}
@keyframes s{to{transform:rotate(360deg)}}
h1{font-size:1.1rem;margin:0 0 .5rem;font-weight:600}
p{margin:0;font-size:.9rem;opacity:.75}
</style>
</head>
<body>
<main class="card" role="status" aria-live="polite">
<div class="spinner" aria-hidden="true"></div>
<h1>Waking machine %s…</h1>
<p>Resuming sandbox from sleep. This page will open automatically.</p>
</main>
<script>setTimeout(function(){location.reload()},350);</script>
</body>
</html>`, escaped, escaped)
	return true
}
