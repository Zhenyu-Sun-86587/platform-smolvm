// Package agentauth implements personal subscription login and guest credential formats.
package agentauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
)

const (
	Codex  = "codex"
	Claude = "claude-code"
	Google = "antigravity"
)

var Providers = []string{Claude, Codex, Google}
var ErrProvider = errors.New("subscription provider request failed")
var ErrConfiguration = errors.New("Google desktop OAuth client is not configured")
var ErrPending = errors.New("device authorization pending")

func Methods(provider string) []string {
	switch provider {
	case Codex:
		return []string{"device_code", "oauth_pkce", "import"}
	case Claude:
		return []string{"oauth_pkce", "setup_token", "import"}
	case Google:
		return []string{"oauth_pkce", "import"}
	}
	return nil
}

type Client struct{ ID, Secret, Authorize, Token, Redirect, Scopes, DeviceBase, Profile string }
type OAuth struct {
	Clients map[string]Client
	HTTP    *http.Client
}

func NewOAuth() *OAuth {
	return &OAuth{HTTP: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, Clients: map[string]Client{
		Codex:  {ID: "app_EMoamEEZ73f0CkXaXp7hrann", Authorize: "https://auth.openai.com/oauth/authorize", Token: "https://auth.openai.com/oauth/token", Redirect: "http://localhost:1455/auth/callback", Scopes: "openid profile email offline_access api.connectors.read api.connectors.invoke", DeviceBase: "https://auth.openai.com"},
		Claude: {Profile: "https://api.anthropic.com/api/oauth/profile", ID: "9d1c250a-e61b-44d9-88ed-5944d1962f5e", Authorize: "https://claude.com/cai/oauth/authorize", Token: "https://platform.claude.com/v1/oauth/token", Redirect: "https://platform.claude.com/oauth/code/callback", Scopes: "user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload"},
		Google: {ID: os.Getenv("SANDBOX_ANTIGRAVITY_CLIENT_ID"), Secret: os.Getenv("SANDBOX_ANTIGRAVITY_CLIENT_SECRET"), Authorize: "https://accounts.google.com/o/oauth2/v2/auth", Token: "https://oauth2.googleapis.com/token", Redirect: "http://127.0.0.1:51121/oauth-callback", Scopes: "openid email profile https://www.googleapis.com/auth/cloud-platform"},
	}}
}

type Start struct {
	FlowID          string `json:"flow_id"`
	Provider        string `json:"provider"`
	Method          string `json:"method"`
	AuthorizeURL    string `json:"authorize_url,omitempty"`
	VerificationURI string `json:"verification_uri,omitempty"`
	UserCode        string `json:"user_code,omitempty"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval,omitempty"`
}
type Flow struct {
	Start
	State, Verifier, DeviceID string
	Label, ReplaceAccountID   string
}

func random() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (o *OAuth) Start(ctx context.Context, provider, method string) (Flow, error) {
	f := Flow{Start: Start{FlowID: "af_" + random(), Provider: provider, Method: method, ExpiresIn: 900}}
	c, ok := o.Clients[provider]
	if !ok {
		return f, registry.ErrInvalid
	}
	switch method {
	case "device_code":
		if provider != Codex {
			return f, registry.ErrInvalid
		}
		data, status, err := o.post(ctx, c.DeviceBase+"/api/accounts/deviceauth/usercode", url.Values{"client_id": {c.ID}}, true)
		if err != nil || status != 200 {
			return f, ErrProvider
		}
		f.DeviceID = str(data, "device_auth_id")
		f.UserCode = str(data, "user_code")
		f.VerificationURI = str(data, "verification_uri")
		if f.DeviceID == "" || f.UserCode == "" {
			return f, ErrProvider
		}
		if f.VerificationURI == "" {
			f.VerificationURI = c.DeviceBase + "/codex/device"
		}
		f.Interval = int(number(data["interval"]))
		if f.Interval <= 0 {
			f.Interval = 5
		}
		if n := int(number(data["expires_in"])); n > 0 && n < 900 {
			f.ExpiresIn = n
		}
	case "oauth_pkce":
		if c.ID == "" {
			return f, ErrConfiguration
		}
		f.Verifier, f.State = random(), random()
		hash := sha256.Sum256([]byte(f.Verifier))
		q := url.Values{"client_id": {c.ID}, "redirect_uri": {c.Redirect}, "response_type": {"code"}, "scope": {c.Scopes}, "state": {f.State}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "code_challenge_method": {"S256"}}
		switch provider {
		case Claude:
			q.Set("code", "true")
		case Codex:
			q.Set("codex_cli_simplified_flow", "true")
			q.Set("id_token_add_organizations", "true")
			q.Set("originator", "codex_cli_rs")
		case Google:
			q.Set("access_type", "offline")
			q.Set("prompt", "consent")
		}
		f.AuthorizeURL = c.Authorize + "?" + q.Encode()
	default:
		return f, registry.ErrInvalid
	}
	return f, nil
}

func (o *OAuth) post(ctx context.Context, endpoint string, fields url.Values, asJSON bool) (map[string]any, int, error) {
	body := fields.Encode()
	media := "application/x-www-form-urlencoded"
	if asJSON {
		obj := map[string]string{}
		for k := range fields {
			obj[k] = fields.Get(k)
		}
		raw, _ := json.Marshal(obj)
		body = string(raw)
		media = "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(body))
	if err != nil {
		return nil, 0, ErrProvider
	}
	req.Header.Set("Content-Type", media)
	req.Header.Set("Accept", "application/json")
	res, err := o.HTTP.Do(req)
	if err != nil {
		return nil, 0, ErrProvider
	}
	defer res.Body.Close()
	var obj map[string]any
	dec := json.NewDecoder(io.LimitReader(res.Body, 256<<10))
	dec.UseNumber()
	err = dec.Decode(&obj)
	if err != nil && res.StatusCode == 200 {
		return nil, res.StatusCode, ErrProvider
	}
	return obj, res.StatusCode, nil
}

type CompleteInput struct {
	FlowID      string          `json:"flow_id,omitempty"`
	Method      string          `json:"method,omitempty"`
	Code        string          `json:"code,omitempty"`
	CallbackURL string          `json:"callback_url,omitempty"`
	SetupToken  string          `json:"setup_token,omitempty"`
	Credentials json.RawMessage `json:"credentials_json,omitempty"`
	Email       string          `json:"account_email,omitempty"`
	Label       string          `json:"label,omitempty"`
	AccountID   string          `json:"account_id,omitempty"`
	AutoSync    *bool           `json:"auto_sync,omitempty"`
	SetDefault  *bool           `json:"set_default,omitempty"`
}

func pastedCode(in CompleteInput, f Flow, c Client) (string, error) {
	code := strings.TrimSpace(in.Code)
	state := ""
	raw := strings.TrimSpace(in.CallbackURL)
	if raw == "" && strings.Contains(code, "://") {
		raw, code = code, ""
	}
	if raw != "" {
		u, err := url.Parse(raw)
		expected, _ := url.Parse(c.Redirect)
		if err != nil || code != "" || u.Scheme != expected.Scheme || u.Host != expected.Host || u.User != nil || u.EscapedPath() != expected.EscapedPath() || u.Fragment != "" {
			return "", registry.ErrInvalid
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(q["code"]) != 1 || len(q["state"]) != 1 || q.Has("error") {
			return "", registry.ErrInvalid
		}
		code, state = q.Get("code"), q.Get("state")
	} else if strings.Contains(code, "#") {
		code, state, _ = strings.Cut(code, "#")
		if state == "" {
			return "", registry.ErrInvalid
		}
	}
	// A bare, manually pasted code is bound to this flow by the PKCE verifier.
	if code == "" || len(code) > 8192 || strings.ContainsAny(code, "\r\n") || (raw != "" || state != "") && subtle.ConstantTimeCompare([]byte(state), []byte(f.State)) != 1 {
		return "", registry.ErrInvalid
	}
	return code, nil
}

func (o *OAuth) Exchange(ctx context.Context, f *Flow, in CompleteInput) (Credential, error) {
	c := o.Clients[f.Provider]
	redirect, verifier := c.Redirect, f.Verifier
	var code string
	if f.Method == "device_code" {
		data, status, err := o.post(ctx, c.DeviceBase+"/api/accounts/deviceauth/token", url.Values{"device_auth_id": {f.DeviceID}, "user_code": {f.UserCode}}, true)
		if err != nil {
			return Credential{}, err
		}
		switch {
		case str(data, "error") == "slow_down":
			f.Interval = min(60, f.Interval+5)
			return Credential{}, ErrPending
		case status == 403 || status == 404 || str(data, "error") == "authorization_pending":
			return Credential{}, ErrPending
		case status != 200:
			return Credential{}, ErrProvider
		}
		code, verifier, redirect = str(data, "authorization_code"), str(data, "code_verifier"), c.DeviceBase+"/deviceauth/callback"
	} else {
		var err error
		code, err = pastedCode(in, *f, c)
		if err != nil {
			return Credential{}, err
		}
	}
	if code == "" || verifier == "" {
		return Credential{}, ErrProvider
	}
	q := url.Values{"client_id": {c.ID}, "grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "code_verifier": {verifier}}
	if f.Provider == Claude {
		q.Set("state", f.State)
	}
	if c.Secret != "" {
		q.Set("client_secret", c.Secret)
	}
	data, status, err := o.post(ctx, c.Token, q, f.Provider == Claude || f.Method == "device_code")
	if err != nil || status != 200 {
		return Credential{}, ErrProvider
	}
	credential, err := fromToken(f.Provider, data, Credential{})
	if err == nil && len(credential.Scopes) == 0 {
		credential.Scopes = strings.Fields(c.Scopes)
	}
	if err == nil && f.Provider == Claude && c.Profile != "" {
		req, e := http.NewRequestWithContext(ctx, "GET", c.Profile, nil)
		if e == nil {
			req.Header.Set("Authorization", "Bearer "+credential.Access)
			resp, e := o.HTTP.Do(req)
			if e == nil {
				defer resp.Body.Close()
				var info struct {
					Account struct {
						Email string `json:"email"`
					} `json:"account"`
					Organization struct {
						Plan string `json:"organization_type"`
						Tier string `json:"rate_limit_tier"`
					} `json:"organization"`
				}
				if resp.StatusCode == 200 && json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&info) == nil {
					credential.Plan = planLabel(info.Organization.Plan)
					credential.Tier = info.Organization.Tier
					credential.Email = first(credential.Email, emailLabel(info.Account.Email))
				}
			}
		}
	}
	if credential.Email == "" {
		credential.Email = emailLabel(in.Email)
	}
	return credential, err
}

func (o *OAuth) Refresh(ctx context.Context, provider string, old Credential) (Credential, error) {
	c := o.Clients[provider]
	if provider == Google && str(old.Extra, "client_id") != "" {
		c.ID = str(old.Extra, "client_id")
		c.Secret = str(old.Extra, "client_secret")
	}
	if c.ID == "" {
		return old, ErrConfiguration
	}
	q := url.Values{"client_id": {c.ID}, "grant_type": {"refresh_token"}, "refresh_token": {old.Refresh}}
	if c.Secret != "" {
		q.Set("client_secret", c.Secret)
	}
	data, status, err := o.post(ctx, c.Token, q, provider != Google)
	if err != nil || status != 200 {
		return old, ErrProvider
	}
	return fromToken(provider, data, old)
}

func str(m map[string]any, key string) string { v, _ := m[key].(string); return v }
func number(v any) int64 {
	switch value := v.(type) {
	case json.Number:
		n, _ := value.Int64()
		return n
	case float64:
		return int64(value)
	case int64:
		return value
	case string:
		n, _ := strconv.ParseInt(value, 10, 64)
		return n
	default:
		return 0
	}
}
