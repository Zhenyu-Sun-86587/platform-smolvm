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
)

const (
	Path     = "/v1/git-credentials"
	Git      = "git"
	GH       = "gh"
	Identity = "identity"
)

var (
	ErrInvalid     = errors.New("invalid GitHub credential request")
	ErrUnavailable = errors.New("GitHub credential delivery unavailable")
	validRepo      = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)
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
}

func (c Client) Get(ctx context.Context, request Request) (Response, error) {
	if !request.Valid() {
		return Response{}, ErrInvalid
	}
	if !filepath.IsAbs(c.Socket) || filepath.Clean(c.Socket) != c.Socket ||
		!filepath.IsAbs(c.TokenFile) || filepath.Clean(c.TokenFile) != c.TokenFile {
		return Response{}, ErrUnavailable
	}
	info, err := os.Lstat(c.TokenFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 8192 {
		return Response{}, ErrUnavailable
	}
	secret, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return Response{}, ErrUnavailable
	}
	defer clear(secret)
	token := strings.TrimSpace(string(secret))
	if token == "" || !line(token) {
		return Response{}, ErrUnavailable
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return Response{}, ErrInvalid
	}
	httpRequest, err := http.NewRequestWithContext(ctx, "POST", "http://sandbox-guest"+Path, strings.NewReader(string(raw)))
	if err != nil {
		return Response{}, ErrUnavailable
	}
	httpRequest.Header.Set("Authorization", "Bearer "+token)
	httpRequest.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dial net.Dialer
		return dial.DialContext(ctx, "unix", c.Socket)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	reply, err := client.Do(httpRequest)
	if err != nil {
		return Response{}, ErrUnavailable
	}
	defer reply.Body.Close()
	if reply.StatusCode == http.StatusNoContent {
		return Response{}, nil
	}
	if reply.StatusCode != http.StatusOK {
		return Response{}, ErrUnavailable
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
