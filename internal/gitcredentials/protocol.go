// Package gitcredentials defines the on-demand GitHub credential protocol
// between the attested Guest relay and the local credential helper.
package gitcredentials

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"sandbox-platform/internal/guesttransport"
)

const (
	Path     = "/v1/git-credentials"
	Git      = "git"
	GH       = "gh"
	Identity = "identity"
)

var (
	ErrInvalid       = errors.New("invalid GitHub credential request")
	ErrUnavailable   = errors.New("GitHub credential delivery unavailable")
	ErrReauth        = errors.New("the selected GitHub account requires reauthorization")
	ErrConfiguration = errors.New("the selected GitHub account requires provider configuration")
	validRepo        = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)
)

type Request struct {
	Tool     string `json:"tool"`
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Path     string `json:"path,omitempty"`
	Username string `json:"username,omitempty"`
}

type Response struct {
	Username    string `json:"username,omitempty"`
	Password    string `json:"password,omitempty"`
	CommitName  string `json:"commit_name,omitempty"`
	CommitEmail string `json:"commit_email,omitempty"`
	Managed     bool   `json:"managed,omitempty"`
}

func (r Request) Valid() bool {
	if r.Protocol != "https" || !strings.EqualFold(r.Host, "github.com") ||
		len(r.Username) > 128 || !line(r.Username) {
		return false
	}
	switch r.Tool {
	case Git:
		_, repo, ok := strings.Cut(r.Path, "/")
		return ok && len(r.Path) <= 256 && validRepo.MatchString(r.Path) && repo != "." && repo != ".."
	case GH, Identity:
		return r.Path == "" && r.Username == ""
	default:
		return false
	}
}

func line(value string) bool {
	return !strings.ContainsAny(value, "\x00\r\n")
}

type Client struct {
	Socket, TokenFile string
	GuestRelayPort    uint32
}

func (c Client) Enabled() bool {
	return c.Socket != "" || c.TokenFile != "" || c.GuestRelayPort != 0
}

func (c Client) Get(ctx context.Context, request Request) (Response, error) {
	if !request.Valid() {
		return Response{}, ErrInvalid
	}
	if !c.Enabled() {
		return Response{}, ErrUnavailable
	}
	explicit := c.Socket != "" || c.TokenFile != ""
	transport := &http.Transport{DisableKeepAlives: !explicit, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		if explicit {
			var dial net.Dialer
			return dial.DialContext(ctx, "unix", c.Socket)
		}
		return guesttransport.DialHost(ctx, c.GuestRelayPort)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	token, err := c.relayToken(ctx, client, explicit)
	if err != nil || token == "" {
		return Response{}, err
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return Response{}, ErrInvalid
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://sandbox-guest"+Path, strings.NewReader(string(raw)))
	if err != nil {
		return Response{}, ErrUnavailable
	}
	httpRequest.Header.Set("Authorization", "Bearer "+token)
	httpRequest.Header.Set("Content-Type", "application/json")
	reply, err := client.Do(httpRequest)
	if err != nil {
		return Response{}, ErrUnavailable
	}
	defer reply.Body.Close()
	if reply.StatusCode == http.StatusNoContent {
		return Response{}, nil
	}
	if reply.StatusCode != http.StatusOK {
		var fault struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(reply.Body, 4096)).Decode(&fault)
		switch fault.Error.Code {
		case "ACCOUNT_REAUTH_REQUIRED":
			return Response{}, ErrReauth
		case "ACCOUNT_CONFIGURATION_REQUIRED":
			return Response{}, ErrConfiguration
		default:
			return Response{}, ErrUnavailable
		}
	}
	var out Response
	decoder := json.NewDecoder(io.LimitReader(reply.Body, 32<<10))
	if err := decoder.Decode(&out); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return Response{}, ErrUnavailable
	}
	if request.Tool == Identity {
		if out.Username != "" || out.Password != "" || !line(out.CommitName) || !line(out.CommitEmail) {
			return Response{}, ErrUnavailable
		}
	} else if out.Username == "" || out.Password == "" || !line(out.Username) || !line(out.Password) {
		return Response{}, ErrUnavailable
	}
	return out, nil
}

func (c Client) relayToken(ctx context.Context, client *http.Client, explicit bool) (string, error) {
	if !explicit {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://sandbox-guest/v1/guest/credential",
			strings.NewReader(`{"action":"git.credentials.use"}`))
		if err != nil {
			return "", ErrUnavailable
		}
		request.Header.Set("Content-Type", "application/json")
		reply, err := client.Do(request)
		if err != nil {
			return "", ErrUnavailable
		}
		defer reply.Body.Close()
		if reply.StatusCode == http.StatusForbidden {
			return "", nil
		}
		if reply.StatusCode != http.StatusOK {
			return "", ErrUnavailable
		}
		var credential struct {
			Token     string    `json:"token"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		if err := json.NewDecoder(io.LimitReader(reply.Body, 4096)).Decode(&credential); err != nil ||
			len(credential.Token) != 47 || !strings.HasPrefix(credential.Token, "sbg_") ||
			!line(credential.Token) || !credential.ExpiresAt.After(time.Now()) {
			return "", ErrUnavailable
		}
		return credential.Token, nil
	}
	if !filepath.IsAbs(c.Socket) || filepath.Clean(c.Socket) != c.Socket ||
		!filepath.IsAbs(c.TokenFile) || filepath.Clean(c.TokenFile) != c.TokenFile {
		return "", ErrUnavailable
	}
	info, err := os.Lstat(c.TokenFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 8192 {
		return "", ErrUnavailable
	}
	secret, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return "", ErrUnavailable
	}
	defer clear(secret)
	token := strings.TrimSpace(string(secret))
	if token == "" || !line(token) {
		return "", ErrUnavailable
	}
	return token, nil
}

// Helper implements git credential's stdin/stdout protocol. Credentials are
// written only in response to the helper's get action.
func Helper(ctx context.Context, client Client, action string, in io.Reader, out io.Writer) error {
	if action == "store" || action == "erase" {
		return nil
	}
	if action != "get" {
		return ErrInvalid
	}
	r := Request{Tool: Git}
	var explicit bool
	scanner := bufio.NewScanner(io.LimitReader(in, 32<<10))
	for scanner.Scan() {
		text := scanner.Text()
		if text == "" {
			break
		}
		field, value, ok := strings.Cut(text, "=")
		if !ok {
			return ErrInvalid
		}
		switch field {
		case "protocol":
			r.Protocol = value
		case "host":
			r.Host = value
		case "path":
			r.Path = value
		case "username":
			r.Username = value
		case "password", "credential":
			explicit = explicit || value != ""
		}
	}
	if err := scanner.Err(); err != nil {
		return ErrInvalid
	}
	if explicit || !r.Valid() {
		return nil
	}
	value, err := client.Get(ctx, r)
	if err != nil || value.Password == "" {
		return err
	}
	_, err = fmt.Fprintf(out, "username=%s\npassword=%s\n\n", value.Username, value.Password)
	return err
}
