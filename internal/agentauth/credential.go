package agentauth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/mail"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
)

type Credential struct {
	Access, Refresh, IDToken, AccountID, Email, Plan, Tier string
	Expires                                                int64 // Unix seconds, zero when the provider supplies no expiry
	Scopes                                                 []string
	Extra                                                  map[string]any // native Antigravity fields survive import and rotation
}

func claims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	return m
}
func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
func emailLabel(v string) string {
	a, err := mail.ParseAddress(v)
	if err == nil && a.Address == v && len(v) <= 254 {
		return v
	}
	return ""
}
func planLabel(v string) string {
	if len(v) > 64 || strings.ContainsAny(v, "@\r\n") {
		return ""
	}
	return v
}

func fromToken(provider string, m map[string]any, old Credential) (Credential, error) {
	old.Access = str(m, "access_token")
	if strings.TrimSpace(old.Access) == "" {
		return old, registry.ErrInvalid
	}
	old.Refresh = first(str(m, "refresh_token"), old.Refresh)
	old.IDToken = first(str(m, "id_token"), old.IDToken)
	old.Expires = 0
	if n := number(m["expires_at"]); n > 0 {
		old.Expires = n
	} else if n := number(m["expires_in"]); n > 0 {
		old.Expires = time.Now().Unix() + n
	}
	id, access := claims(old.IDToken), claims(old.Access)
	if old.Expires == 0 {
		old.Expires = number(access["exp"])
	}
	old.Email = emailLabel(first(str(id, "email"), str(m, "email"), old.Email))
	if sc := str(m, "scope"); sc != "" {
		old.Scopes = strings.Fields(sc)
	}
	switch provider {
	case Codex:
		for _, jwt := range []map[string]any{access, id} {
			auth, _ := jwt["https://api.openai.com/auth"].(map[string]any)
			old.AccountID = first(str(auth, "chatgpt_account_id"), old.AccountID)
			old.Plan = planLabel(first(str(auth, "chatgpt_plan_type"), old.Plan))
		}
		old.AccountID = first(str(m, "account_id"), old.AccountID)
	case Claude:
		account, _ := m["account"].(map[string]any)
		old.Email = emailLabel(first(str(account, "email_address"), old.Email))
		old.AccountID = first(str(account, "uuid"), old.AccountID)
	case Google:
		if old.Extra == nil {
			old.Extra = map[string]any{}
		}
		for k, v := range m {
			old.Extra[k] = v
		}
		if n := number(m["expiry_date"]); n > 0 {
			old.Expires = n / 1000
		}
		if v, err := time.Parse(time.RFC3339, str(m, "expiry")); err == nil && old.Expires == 0 {
			old.Expires = v.Unix()
		}
	}
	if old.Expires < 0 || old.Expires > 253402300799 {
		return old, registry.ErrInvalid
	}
	return old, nil
}

func Import(provider string, in CompleteInput) (Credential, error) {
	var c Credential
	if in.Method == "setup_token" {
		if provider != Claude || !strings.HasPrefix(in.SetupToken, "sk-ant-oat01-") || len(in.SetupToken) <= len("sk-ant-oat01-") || len(in.SetupToken) > 8192 || strings.ContainsAny(in.SetupToken, " \t\r\n") {
			return c, registry.ErrInvalid
		}
		c.Access = in.SetupToken
		c.Scopes = []string{"user:inference"}
		c.Email = emailLabel(in.Email)
		return c, nil
	}
	raw := in.Credentials
	if len(raw) > 0 && raw[0] == '"' {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return c, registry.ErrInvalid
		}
		raw = []byte(value)
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if len(raw) > 96<<10 || dec.Decode(&m) != nil || m == nil || dec.Decode(new(any)) != io.EOF {
		return c, registry.ErrInvalid
	}
	switch provider {
	case Codex:
		if tokens, ok := m["tokens"].(map[string]any); ok {
			m = tokens
		}
	case Claude:
		if nested, ok := m["claudeAiOauth"].(map[string]any); ok {
			m = nested
		}
		if token := str(m, "accessToken"); token != "" {
			m["access_token"] = token
			m["refresh_token"] = str(m, "refreshToken")
			m["expires_at"] = number(m["expiresAt"]) / 1000
		}
		c.Plan = planLabel(str(m, "subscriptionType"))
		c.Tier = str(m, "rateLimitTier")
		if scopes, ok := m["scopes"].([]any); ok {
			for _, v := range scopes {
				if s, ok := v.(string); ok {
					c.Scopes = append(c.Scopes, s)
				}
			}
		}
	case Google:
		// agy owns its native JSON profile format. Preserve opaque profiles
		// across CLI versions, including the native refresh state.
		if _, standard := m["access_token"]; !standard && len(m) > 0 {
			c.Extra = m
			c.Email = emailLabel(in.Email)
			return c, nil
		}
	default:
		return c, registry.ErrInvalid
	}
	c, err := fromToken(provider, m, c)
	if c.Email == "" {
		c.Email = emailLabel(in.Email)
	}
	return c, err
}

func (c Credential) File(provider string) map[string]any {
	switch provider {
	case Codex:
		return map[string]any{"auth_mode": "chatgpt", "tokens": map[string]string{"access_token": c.Access, "refresh_token": c.Refresh, "id_token": c.IDToken, "account_id": c.AccountID}, "last_refresh": time.Now().UTC().Format(time.RFC3339)}
	case Claude:
		obj := map[string]any{"accessToken": c.Access, "scopes": c.Scopes}
		if c.Refresh != "" {
			obj["refreshToken"] = c.Refresh
		}
		if c.Expires != 0 {
			obj["expiresAt"] = c.Expires * 1000
		}
		if c.Plan != "" {
			obj["subscriptionType"] = c.Plan
		}
		if c.Tier != "" {
			obj["rateLimitTier"] = c.Tier
		}
		return map[string]any{"claudeAiOauth": obj}
	default:
		obj := map[string]any{}
		for k, v := range c.Extra {
			obj[k] = v
		}
		if c.Access == "" {
			return obj
		}
		obj["access_token"] = c.Access
		if c.Refresh != "" {
			obj["refresh_token"] = c.Refresh
		}
		if c.Expires > 0 {
			if _, ok := obj["expires_at"]; ok {
				obj["expires_at"] = c.Expires
			}
			obj["expiry_date"] = c.Expires * 1000
			obj["expiry"] = time.Unix(c.Expires, 0).UTC().Format(time.RFC3339)
		}
		if obj["token_type"] == nil {
			obj["token_type"] = "Bearer"
		}
		return obj
	}
}
