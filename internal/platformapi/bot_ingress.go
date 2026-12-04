package platformapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

const botCookie = "__Host-sandbox-bot"
const botPath = "/.sandbox/bot"

type botVerifier struct {
	siteKey, secret string
	verify          func(context.Context, string, string) bool
}

func loadBotVerifier(c config.BotIngress) (*botVerifier, error) {
	if c.SiteKey == "" {
		return nil, nil
	}
	b, err := os.ReadFile(c.SecretFile)
	if err != nil {
		return nil, err
	}
	secret := strings.TrimSpace(string(b))
	if secret == "" || len(secret) > 4096 {
		return nil, errors.New("invalid Turnstile secret")
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return &botVerifier{siteKey: c.SiteKey, secret: secret, verify: func(ctx context.Context, host, token string) bool {
		form := url.Values{"secret": {secret}, "response": {token}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://challenges.cloudflare.com/turnstile/v0/siteverify", strings.NewReader(form.Encode()))
		if err != nil {
			return false
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res, err := client.Do(req)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		var result struct {
			Success  bool   `json:"success"`
			Hostname string `json:"hostname"`
			Action   string `json:"action"`
		}
		return res.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&result) == nil &&
			result.Success && strings.EqualFold(result.Hostname, host) && result.Action == "sandbox_default_https"
	}}, nil
}

func (b *botVerifier) cookieSignature(host string, revision int64, until string) string {
	mac := hmac.New(sha256.New, []byte(b.secret))
	_, _ = io.WriteString(mac, "sandbox-default-https/v1\x00"+host+"\x00"+strconv.FormatInt(revision, 10)+"\x00"+until)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (b *botVerifier) passed(r *http.Request, host string, revision int64) bool {
	if b == nil {
		return false
	}
	cookie, err := r.Cookie(botCookie)
	if err != nil || len(cookie.Value) > 80 {
		return false
	}
	expiry, digest, ok := strings.Cut(cookie.Value, ".")
	until, err := strconv.ParseInt(expiry, 10, 64)
	return ok && err == nil && time.Now().Unix() < until &&
		hmac.Equal([]byte(digest), []byte(b.cookieSignature(host, revision, expiry)))
}

func (s *Server) botRequired(ctx context.Context, mid string, v ingressSettings) (bool, error) {
	switch v.BotProtection {
	case "on":
		return true, nil
	case "sleep_only":
		m, err := s.DB.GetMachine(ctx, mid)
		if err != nil {
			return false, err
		}
		return servicePower(m.CurrentBinding) != registry.PowerRunning, nil
	default:
		return false, nil
	}
}

func (s *Server) checkBotAdmission(r *http.Request, ctx context.Context, mid string, v ingressSettings) error {
	required, err := s.botRequired(ctx, mid, v)
	if err != nil {
		return err
	}
	if required && !s.ingress.botVerifier.passed(r, requestHostname(r.Host), v.Revision) {
		return &lifecycle.Failure{Code: "BOT_CHECK_REQUIRED", Message: "complete the default HTTPS browser check first"}
	}
	return nil
}

var botHTML = template.Must(template.New("bot").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Browser check</title>
<script src="https://challenges.cloudflare.com/turnstile/v0/api.js" async defer></script>
<main><h1>Browser check</h1><p>Complete the check to open the machine website.</p>
<form method="post" action="/.sandbox/bot"><input type="hidden" name="next" value="{{.Next}}">
<div class="cf-turnstile" data-sitekey="{{.SiteKey}}" data-action="sandbox_default_https"></div>
<button type="submit">Continue</button></form></main></html>`))

func botReturnPath(raw string) string {
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.IsAbs() || u.Host != "" || len(raw) > 2048 || !strings.HasPrefix(raw, "/") ||
		strings.HasPrefix(raw, "//") || strings.Contains(u.Path, "\\") || strings.HasPrefix(u.Path, "/.sandbox/") ||
		strings.HasPrefix(u.Path, "//") {
		return "/"
	}
	return u.RequestURI()
}

func (s *Server) botChallenge(w http.ResponseWriter, r *http.Request, mid string, settings ingressSettings) bool {
	host := requestHostname(r.Host)
	bot := s.ingress.botVerifier
	required, err := s.botRequired(r.Context(), mid, settings)
	if err != nil {
		fail(w, r, err)
		return true
	}
	if r.URL.Path != botPath && (!required || bot.passed(r, host, settings.Revision)) {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set(gateway.ForwardingHeader, "not_started")
	if settings.BotProtection == "off" && r.URL.Path == botPath {
		fail(w, r, registry.ErrNotFound)
		return true
	}
	if bot == nil {
		http.Error(w, "Default HTTPS browser check is unavailable", http.StatusServiceUnavailable)
		return true
	}
	if r.Method == http.MethodPost && r.URL.Path == botPath {
		if r.Header.Get("Origin") != "https://"+r.Host || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			http.Error(w, "Invalid browser check request", http.StatusForbidden)
			return true
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		if r.ParseForm() == nil {
			token := r.PostForm.Get("cf-turnstile-response")
			if len(token) > 0 && len(token) <= 2048 && bot.verify(r.Context(), host, token) {
				expires := time.Now().Add(24 * time.Hour)
				until := strconv.FormatInt(expires.Unix(), 10)
				http.SetCookie(w, &http.Cookie{Name: botCookie, Value: until + "." + bot.cookieSignature(host, settings.Revision, until),
					Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 86400, Expires: expires})
				http.Redirect(w, r, botReturnPath(r.PostForm.Get("next")), http.StatusSeeOther)
				return true
			}
		}
		http.Error(w, "Browser check failed", http.StatusServiceUnavailable)
		return true
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// A native form POST sends Origin: null under no-referrer. Keep the
	// same-origin Origin check and omit the referrer to the external widget.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src https://challenges.cloudflare.com; frame-src https://challenges.cloudflare.com; connect-src https://challenges.cloudflare.com; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = botHTML.Execute(w, struct{ Next, SiteKey string }{botReturnPath(r.URL.RequestURI()), bot.siteKey})
	return true
}
