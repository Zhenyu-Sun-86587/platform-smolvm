package accounts

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type GitHubInstallation struct {
	AppID          int64  `json:"app_id"`
	InstallationID int64  `json:"installation_id"`
	Account        string `json:"account"`
}

type GitHubApp struct {
	client *http.Client
	origin string
	key    *rsa.PrivateKey
	GitHubInstallation
}

var ErrRepositoryOutsideInstallation = errors.New("repository is outside the GitHub App installation")

func NewGitHubApp(installation GitHubInstallation, privateKey []byte) (*GitHubApp, error) {
	block, rest := pem.Decode(privateKey)
	if installation.AppID < 1 || installation.InstallationID < 1 || block == nil || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("expected an app ID, an installation ID, and a single PEM-encoded RSA private key")
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, _ = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
		key, _ = parsed.(*rsa.PrivateKey)
	}
	if key == nil || key.N.BitLen() < 2048 {
		return nil, errors.New("expected a GitHub App RSA private key of at least 2048 bits")
	}
	return &GitHubApp{
		GitHubInstallation: installation, key: key, origin: "https://api.github.com",
		client: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func (a *GitHubApp) jwt() (string, error) {
	now := time.Now()
	claims, err := json.Marshal(struct {
		Issuer int64 `json:"iss"`
		Issued int64 `json:"iat"`
		Expiry int64 `json:"exp"`
	}{a.AppID, now.Add(-time.Minute).Unix(), now.Add(5 * time.Minute).Unix()})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	content := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	hash := sha256.Sum256([]byte(content))
	signature, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, hash[:])
	if err != nil {
		return "", err
	}
	return content + "." + encode(signature), nil
}

func (a *GitHubApp) api(ctx context.Context, method, suffix string, input, output any, status int) error {
	token, err := a.jwt()
	if err != nil {
		return ErrUnavailable
	}
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return ErrUnavailable
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("%s/app/installations/%d%s", a.origin, a.InstallationID, suffix), body)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case status:
		if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(output); err != nil {
			return ErrUnavailable
		}
		return nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return ErrReauth
	case http.StatusUnprocessableEntity:
		return ErrRepositoryOutsideInstallation
	default:
		return ErrUnavailable
	}
}

func (a *GitHubApp) Inspect(ctx context.Context) (GitHubInstallation, error) {
	var installation struct {
		ID          int64      `json:"id"`
		App         int64      `json:"app_id"`
		SuspendedAt *time.Time `json:"suspended_at"`
		Account     struct {
			Login string `json:"login"`
		} `json:"account"`
	}
	if err := a.api(ctx, http.MethodGet, "", nil, &installation, http.StatusOK); err != nil {
		return GitHubInstallation{}, err
	}
	if installation.ID != a.InstallationID || installation.App != a.AppID || installation.Account.Login == "" || installation.SuspendedAt != nil {
		return GitHubInstallation{}, ErrReauth
	}
	return GitHubInstallation{AppID: a.AppID, InstallationID: a.InstallationID, Account: installation.Account.Login}, nil
}

func (a *GitHubApp) Token(ctx context.Context, repository string) (string, error) {
	input := struct {
		Repositories []string `json:"repositories,omitempty"`
	}{}
	if repository != "" {
		owner, name, ok := strings.Cut(repository, "/")
		if !ok || !strings.EqualFold(a.Account, owner) {
			return "", ErrRepositoryOutsideInstallation
		}
		// A real repository can end in .git. Try the literal remote path first.
		input.Repositories = []string{name}
	}
	var reply struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	err := a.api(ctx, http.MethodPost, "/access_tokens", input, &reply, http.StatusCreated)
	if errors.Is(err, ErrRepositoryOutsideInstallation) && len(input.Repositories) == 1 && strings.HasSuffix(input.Repositories[0], ".git") {
		input.Repositories[0] = strings.TrimSuffix(input.Repositories[0], ".git")
		err = a.api(ctx, http.MethodPost, "/access_tokens", input, &reply, http.StatusCreated)
	}
	if err != nil {
		return "", err
	}
	if reply.Token == "" || len(reply.Token) > 16<<10 || strings.ContainsAny(reply.Token, "\r\n\x00") || !reply.ExpiresAt.After(time.Now()) {
		return "", ErrUnavailable
	}
	return reply.Token, nil
}
