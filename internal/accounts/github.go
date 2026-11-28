package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const GitHubCallbackPath = "/v1/credential-accounts/git/github/oauth-callback"

type GitHub interface {
	start(state, challenge string) (string, error)
	exchange(context.Context, string, string) (oauthGrant, error)
	refresh(context.Context, string) (oauthGrant, error)
}

type GitHubOAuth struct {
	ClientID, ClientSecretFile, RedirectURI string
	client                                  *http.Client
}

type oauthGrant struct {
	credential sealedCredential
	expiry     *time.Time
	scopes     []string
	identity   string
	login      string
}

func (g *GitHubOAuth) start(state, challenge string) (string, error) {
	if _, err := g.secret(); err != nil {
		return "", err
	}
	query := url.Values{"client_id": {g.ClientID}, "redirect_uri": {g.RedirectURI},
		"scope": {"repo user:email"}, "state": {state}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}, "prompt": {"select_account"}}
	return "https://github.com/login/oauth/authorize?" + query.Encode(), nil
}

func (g *GitHubOAuth) secret() (string, error) {
	redirect, err := url.Parse(g.RedirectURI)
	if err != nil || redirect.Scheme != "https" || redirect.Hostname() == "" ||
		redirect.User != nil || redirect.RawQuery != "" || redirect.Fragment != "" || redirect.Path != GitHubCallbackPath ||
		!validLine(g.ClientID, 255) || g.ClientID == "" || !filepath.IsAbs(g.ClientSecretFile) {
		return "", ErrPrerequisite
	}
	info, err := os.Lstat(g.ClientSecretFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 8192 {
		return "", ErrPrerequisite
	}
	raw, err := os.ReadFile(g.ClientSecretFile)
	if err != nil {
		return "", ErrPrerequisite
	}
	defer clear(raw)
	secret := strings.TrimSpace(string(raw))
	if !validLine(secret, 8192) || secret == "" {
		return "", ErrPrerequisite
	}
	return secret, nil
}

func (g *GitHubOAuth) exchange(ctx context.Context, code, verifier string) (oauthGrant, error) {
	return g.token(ctx, url.Values{"code": {code}, "code_verifier": {verifier}, "redirect_uri": {g.RedirectURI}})
}

func (g *GitHubOAuth) refresh(ctx context.Context, token string) (oauthGrant, error) {
	return g.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}})
}

func (g *GitHubOAuth) token(ctx context.Context, form url.Values) (oauthGrant, error) {
	clientSecret, err := g.secret()
	if err != nil {
		return oauthGrant{}, err
	}
	form.Set("client_id", g.ClientID)
	form.Set("client_secret", clientSecret)
	request, err := http.NewRequestWithContext(ctx, "POST", "https://github.com/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return oauthGrant{}, ErrUnavailable
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var response struct {
		Token          string `json:"access_token"`
		TokenType      string `json:"token_type"`
		Scope          string `json:"scope"`
		ExpiresIn      int64  `json:"expires_in"`
		Refresh        string `json:"refresh_token"`
		RefreshExpires int64  `json:"refresh_token_expires_in"`
		Error          string `json:"error"`
	}
	if err := g.call(request, &response); err != nil {
		return oauthGrant{}, err
	}
	switch response.Error {
	case "bad_verification_code", "bad_refresh_token", "invalid_grant":
		return oauthGrant{}, ErrReauth
	case "":
	default:
		return oauthGrant{}, ErrUnavailable
	}
	if response.Token == "" || !validLine(response.Token, 8192) || !validLine(response.Refresh, 8192) ||
		!strings.EqualFold(response.TokenType, "bearer") {
		return oauthGrant{}, ErrUnavailable
	}
	now := time.Now().UTC()
	expires := func(seconds int64) *time.Time {
		if seconds <= 0 {
			return nil
		}
		value := now.Add(time.Duration(min(seconds, 10*365*24*60*60)) * time.Second)
		return &value
	}
	out := oauthGrant{expiry: expires(response.ExpiresIn),
		credential: sealedCredential{Token: response.Token, RefreshToken: response.Refresh, RefreshExpiresAt: expires(response.RefreshExpires)}}
	out.scopes = strings.FieldsFunc(response.Scope, func(r rune) bool { return r == ',' || r == ' ' })
	slices.Sort(out.scopes)
	out.scopes = slices.Compact(out.scopes)
	if out.scopes == nil {
		out.scopes = []string{}
	}
	if form.Get("grant_type") == "refresh_token" {
		return out, nil
	}
	request, err = http.NewRequestWithContext(ctx, "GET", "https://api.github.com/user", nil)
	if err != nil {
		return oauthGrant{}, ErrUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+response.Token)
	request.Header.Set("Accept", "application/vnd.github+json")
	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := g.call(request, &user); err != nil {
		return oauthGrant{}, err
	}
	if user.ID < 1 || !validLine(user.Login, 128) || user.Login == "" {
		return oauthGrant{}, ErrUnavailable
	}
	out.identity = strconv.FormatInt(user.ID, 10)
	out.login = user.Login
	return out, nil
}

func (g *GitHubOAuth) call(request *http.Request, out any) error {
	client := g.client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	res, err := client.Do(request)
	if err != nil {
		return ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		return ErrReauth
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusBadRequest {
		return ErrUnavailable
	}
	decoder := json.NewDecoder(io.LimitReader(res.Body, 1<<20))
	if err := decoder.Decode(out); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return ErrUnavailable
	}
	return nil
}
