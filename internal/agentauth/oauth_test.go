package agentauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBrowserOAuth(t *testing.T) {
	for _, provider := range Providers {
		t.Run(provider, func(t *testing.T) {
			oauth := NewOAuth()
			client := oauth.Clients[provider]
			client.Profile = ""
			if provider == Google {
				client.ID = "desktop-test"
				client.Secret = "desktop-secret"
			}
			var challenge, state string
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/profile" {
					if r.Header.Get("Authorization") != "Bearer access" {
						t.Error("missing profile token")
					}
					fmt.Fprint(w, `{"account":{"email":"member@example.test"},"organization":{"organization_type":"claude_max","rate_limit_tier":"tier_5"}}`)
					return
				}
				fields := map[string]string{}
				if r.Header.Get("Content-Type") == "application/json" {
					if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
						t.Error(err)
					}
				} else {
					if err := r.ParseForm(); err != nil {
						t.Error(err)
					}
					for k := range r.PostForm {
						fields[k] = r.FormValue(k)
					}
				}
				hash := sha256.Sum256([]byte(fields["code_verifier"]))
				if fields["code"] != "approved" || fields["client_id"] != client.ID || fields["redirect_uri"] != client.Redirect || base64.RawURLEncoding.EncodeToString(hash[:]) != challenge || fields["grant_type"] != "authorization_code" {
					t.Error("invalid token exchange")
				}
				if provider == Claude && fields["state"] != state || provider == Google && fields["client_secret"] != client.Secret {
					t.Error("missing provider exchange parameters")
				}
				fmt.Fprint(w, `{"access_token":"access","refresh_token":"refresh","id_token":"id","expires_in":3600,"scope":"user:inference"}`)
			}))
			defer remote.Close()
			client.Token = remote.URL
			if provider == Claude {
				client.Profile = remote.URL + "/profile"
			}
			oauth.Clients[provider] = client
			f, err := oauth.Start(t.Context(), provider, "oauth_pkce")
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(f.AuthorizeURL)
			q := u.Query()
			challenge, state = q.Get("code_challenge"), q.Get("state")
			if challenge == "" || state == "" || q.Get("code_challenge_method") != "S256" {
				t.Fatal("invalid authorize URL")
			}
			in := CompleteInput{CallbackURL: client.Redirect + "?code=approved&state=wrong"}
			if _, err = oauth.Exchange(t.Context(), &f, in); err == nil {
				t.Fatal("accepted mismatched state")
			}
			if provider == Claude {
				in = CompleteInput{Code: "approved#" + state}
			} else {
				in.CallbackURL = client.Redirect + "?code=approved&state=" + state
			}
			got, err := oauth.Exchange(t.Context(), &f, in)
			if provider == Claude && (got.Email != "member@example.test" || got.Plan != "claude_max" || got.Tier != "tier_5") {
				t.Fatal("missing Claude plan and identity")
			}
			if err != nil || got.Refresh != "refresh" || got.Expires <= time.Now().Unix() {
				t.Fatalf("exchange failed: %v", err)
			}
		})
	}
}

func TestDeviceCodeAndRefresh(t *testing.T) {
	oauth := NewOAuth()
	client := oauth.Clients[Codex]
	var count atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]string
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Error(err)
		}
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			if data["client_id"] != client.ID {
				t.Error("wrong client")
			}
			fmt.Fprint(w, `{"device_auth_id":"device","user_code":"AB-CD","interval":"2"}`)
		case "/api/accounts/deviceauth/token":
			if data["device_auth_id"] != "device" || data["user_code"] != "AB-CD" {
				t.Error("wrong poll")
			}
			if count.Add(1) == 1 {
				w.WriteHeader(403)
				return
			}
			fmt.Fprint(w, `{"authorization_code":"approved","code_verifier":"device-verifier"}`)
		case "/oauth/token":
			if data["grant_type"] == "refresh_token" {
				if data["refresh_token"] != "first" {
					t.Error("wrong refresh")
				}
				fmt.Fprint(w, `{"access_token":"updated","refresh_token":"rotated","expires_in":3600}`)
				return
			}
			if data["code"] != "approved" || data["code_verifier"] != "device-verifier" || !strings.HasSuffix(data["redirect_uri"], "/deviceauth/callback") {
				t.Error("wrong exchange")
			}
			fmt.Fprint(w, `{"access_token":"access","refresh_token":"first","id_token":"id"}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer remote.Close()
	client.DeviceBase = remote.URL
	client.Token = remote.URL + "/oauth/token"
	oauth.Clients[Codex] = client
	f, err := oauth.Start(t.Context(), Codex, "device_code")
	if err != nil || f.UserCode != "AB-CD" || f.Interval != 2 {
		t.Fatal(err)
	}
	if _, err := oauth.Exchange(context.Background(), &f, CompleteInput{}); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	cred, err := oauth.Exchange(t.Context(), &f, CompleteInput{})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := oauth.Refresh(t.Context(), Codex, cred)
	if err != nil || updated.Refresh != "rotated" || updated.IDToken != "id" {
		t.Fatal("invalid refresh", err)
	}
}

func TestNativeImports(t *testing.T) {
	claude, err := Import(Claude, CompleteInput{Credentials: json.RawMessage(`{"claudeAiOauth":{"accessToken":"c","refreshToken":"r","subscriptionType":"max","expiresAt":1750999999999,"scopes":["user:inference"]}}`)})
	if err != nil || claude.Expires != 1750999999 || claude.Refresh != "r" || claude.Plan != "max" {
		t.Fatal("Claude native import", err)
	}
	profile := `{"nativeId":9007199254740993,"profile":"native-v1","refresh":"native-secret"}`
	google, err := Import(Google, CompleteInput{Credentials: json.RawMessage(profile)})
	if err != nil {
		t.Fatal(err)
	}
	written, err := json.Marshal(google.File(Google))
	if err != nil || string(written) != profile {
		t.Fatal("opaque native fields changed")
	}
}
