package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlanCLIGuestCopyUsesTargetFileGrant(t *testing.T) {
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	data := []byte{0, 0xff, '\n'}
	file := filepath.Join(tree, "sub", "data")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	const token = "sbg_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var writes, rejected int
	wire := guestBridgeTestWire(func(r *http.Request) (*http.Response, error) {
		reply := func(status int, jsonBody string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(jsonBody))}, nil
		}
		switch r.URL.Path {
		case "/v1/guest/credential":
			var selector guestCredentialSelector
			if err := json.NewDecoder(r.Body).Decode(&selector); err != nil || selector.Action != "machine.files" ||
				r.Header.Get("Authorization") != "" {
				t.Fatalf("unexpected credential request: %+v, %v", selector, err)
			}
			switch selector.Target {
			case "m_allowed":
				return reply(200, fmt.Sprintf(`{"token":%q,"expires_at":%q}`, token, time.Now().Add(time.Minute).Format(time.RFC3339)))
			case "m_denied":
				rejected++
				return reply(403, `{"error":{"code":"FORBIDDEN","message":"permission denied"}}`)
			default:
				t.Fatalf("unscoped target: %+v", selector)
			}
		case "/v1/control":
			if r.Header.Get("Authorization") != "" {
				t.Fatal("control request carried a personal or file credential")
			}
			return reply(200, `{"control_epoch":"epoch"}`)
		}
		if r.Header.Get("Authorization") != "Bearer "+token || !strings.HasPrefix(r.URL.Path, "/v1/machines/m_allowed/files/v2/") {
			t.Fatalf("wrong credential or target: %s", r.URL.Path)
		}
		switch r.Method + " " + filepath.Base(r.URL.Path) {
		case "GET capabilities":
			return reply(200, `{"version":2,"home":"/root"}`)
		case "GET stat":
			if r.URL.Query().Get("path") != "/tmp/incoming" {
				t.Fatalf("unexpected destination: %s", r.URL)
			}
			return reply(200, `{"type":"directory"}`)
		case "PUT write", "PUT archive":
			writes++
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			sum := fmt.Sprintf("%x", sha256.Sum256(body))
			if r.Header.Get("X-Content-SHA256") != sum {
				t.Fatal("missing content verification")
			}
			target := r.URL.Query().Get("path")
			switch filepath.Base(r.URL.Path) {
			case "write":
				if target != "/tmp/incoming/data" || !bytes.Equal(body, data) {
					t.Fatalf("wrong file target %q or bytes %x", target, body)
				}
			case "archive":
				archive := tar.NewReader(bytes.NewReader(body))
				if target != "/tmp/incoming" {
					t.Fatalf("wrong archive parent: %q", target)
				}
				for _, name := range []string{"tree", "tree/sub", "tree/sub/data"} {
					header, err := archive.Next()
					if err != nil || strings.TrimSuffix(header.Name, "/") != name {
						t.Fatalf("want archive member %q, got %+v (%v)", name, header, err)
					}
				}
				if got, err := io.ReadAll(archive); err != nil || !bytes.Equal(got, data) {
					t.Fatalf("archive file bytes %x: %v", got, err)
				}
			}
			return reply(200, fmt.Sprintf(`{"id":%q,"state":"completed","bytes":%d,"sha256":%q}`, r.Header.Get("Idempotency-Key"), len(body), sum))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
		}
		return nil, nil
	})
	client := &client{base: &url.URL{Scheme: "http", Host: guestRelayAuthority}, token: "personal-token", jsonOutput: true,
		http: &http.Client{Transport: &guestRelayTransport{wire: wire, cache: make(map[guestCredentialSelector]guestRelayCredential)}}}
	for _, args := range [][]string{{file, "m_allowed:/tmp/incoming"}, {"-r", tree, "m_allowed:/tmp/incoming"},
		{file, "m_denied:/tmp/incoming"}, {"-r", tree, "m_denied:/tmp/incoming"}} {
		cmd := client.fileV2CopyCommand()
		cmd.SetArgs(args)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		err := cmd.ExecuteContext(t.Context())
		if strings.HasPrefix(args[len(args)-1], "m_denied:") {
			if err == nil || !strings.Contains(err.Error(), "FORBIDDEN") || out.Len() != 0 {
				t.Fatalf("denied copy produced %s, %v", &out, err)
			}
		} else if err != nil || !strings.Contains(out.String(), `"state":"completed"`) {
			t.Fatalf("authorized copy produced %s, %v", &out, err)
		}
	}
	if writes != 2 || rejected != 2 {
		t.Fatalf("got %d writes and %d refused credential requests", writes, rejected)
	}
}
