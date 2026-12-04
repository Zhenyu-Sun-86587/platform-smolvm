package accounts

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGitHubAppInstallationToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(token, ".")
		if !ok || len(parts) != 3 || r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Error("missing GitHub protocol headers")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err != nil || rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig) != nil {
			t.Error("invalid JWT signature")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/app/installations/11":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 11, "app_id": 7, "account": map[string]string{"login": "Acme"}})
		case r.Method == "POST" && r.URL.Path == "/app/installations/11/access_tokens":
			var selection struct{ Repositories []string }
			if err := json.NewDecoder(r.Body).Decode(&selection); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(selection.Repositories) > 0 && selection.Repositories[0] != "approved" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			w.WriteHeader(http.StatusCreated)
			token := "installation-restricted"
			if len(selection.Repositories) == 0 {
				token = "installation"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token": token, "expires_at": time.Now().Add(time.Hour)})
		default:
			t.Error("invalid provider path", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()
	raw := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	app, err := NewGitHubApp(GitHubInstallation{AppID: 7, InstallationID: 11}, raw)
	if err != nil {
		t.Fatal(err)
	}
	app.origin, app.client = provider.URL, provider.Client()
	app.GitHubInstallation, err = app.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]string{"acme/approved.git": "installation-restricted", "": "installation"} {
		if token, err := app.Token(t.Context(), repo); err != nil || token != want {
			t.Fatalf("token for %q: %q %v", repo, token, err)
		}
	}
	for _, repo := range []string{"acme/refused", "another/approved"} {
		if token, err := app.Token(t.Context(), repo); !errors.Is(err, ErrRepositoryOutsideInstallation) || token != "" {
			t.Fatalf("outside token for %q: %q %v", repo, token, err)
		}
	}
}
