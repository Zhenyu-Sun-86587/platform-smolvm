package accounts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

func accountFixture(t *testing.T, github GitHub) *Service {
	t.Helper()
	state := t.TempDir()
	db, err := registry.Open(t.Context(), filepath.Join(state, "registry.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var present bool
	if queryErr := db.DB().QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='credential_accounts')").Scan(&present); queryErr != nil {
		t.Fatal(queryErr)
	}
	if !present {
		schema, err := os.ReadFile(filepath.Join("..", "..", "migrations", "pending", "m03_credential_accounts.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().ExecContext(t.Context(), string(schema)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.DB().ExecContext(t.Context(), `INSERT INTO templates (id,name,version,image_digest,spec_json,capabilities_json)
		VALUES ('template','template',1,'fixture','{}','{}');
		INSERT INTO machines (id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('machine','machine','template',1,0,'stopped','{}','{}',0)`); err != nil {
		t.Fatal(err)
	}
	return New(db, sealed.New(state), github)
}

func accountTx[T any](ctx context.Context, svc *Service, run func(*sql.Tx) (T, error)) (T, error) {
	var zero T
	tx, err := svc.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	out, err := run(tx)
	if err != nil {
		return zero, err
	}
	return out, tx.Commit()
}

func TestCredentialAccountsSelectionIsolationAndConcurrentRotation(t *testing.T) {
	ctx := t.Context()
	svc := accountFixture(t, nil)
	choice := Choice{Kind: Model, Provider: "codex"}
	save := func(id string, revision int64, alias, token string) (Metadata, error) {
		return accountTx(ctx, svc, func(tx *sql.Tx) (Metadata, error) {
			return svc.SaveManualTx(ctx, tx, Model, "codex", id, revision, Mutation{Alias: alias, Token: token})
		})
	}
	first, err := save("", 0, "first", "fixture-first-v1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := save("", 0, "second", "fixture-second-v1")
	if err != nil {
		t.Fatal(err)
	}
	set := func(c Choice, next Selection) Selection {
		t.Helper()
		selection, err := accountTx(ctx, svc, func(tx *sql.Tx) (Selection, error) {
			return svc.SetSelectionTx(ctx, tx, c, next)
		})
		if err != nil {
			t.Fatal(err)
		}
		return selection
	}
	set(choice, Selection{Mode: ModeAccount, AccountID: first.ID})
	choice.MachineID = "machine"
	machine := set(choice, Selection{Mode: ModeAccount, AccountID: second.ID})
	check := func(c Choice, wantSource, wantToken string) {
		t.Helper()
		resolved, secret, err := svc.Open(ctx, c)
		if err != nil || resolved.Source != wantSource || secret.Token != wantToken {
			t.Fatalf("selection source=%s, credential matched=%t, error=%v", resolved.Source, secret.Token == wantToken, err)
		}
		raw, err := json.Marshal(resolved)
		if err != nil || strings.Contains(string(raw), "fixture-") {
			t.Fatal("selection returned credential material", err)
		}
	}
	check(choice, "machine", "fixture-second-v1")
	override := choice
	override.AccountID = first.ID
	check(override, "session", "fixture-first-v1")

	var rotations sync.WaitGroup
	results := make(chan error, 3)
	for _, item := range []struct {
		current Metadata
		token   string
	}{{first, "fixture-first-v2"}, {first, "fixture-first-v2"}, {second, "fixture-second-v2"}} {
		rotations.Go(func() {
			_, err := save(item.current.ID, item.current.Revision, item.current.Alias, item.token)
			results <- err
		})
	}
	rotations.Wait()
	close(results)
	conflicts := 0
	for err := range results {
		if errors.Is(err, registry.ErrRevision) {
			conflicts++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if conflicts != 1 {
		t.Fatalf("expected exactly one rejected concurrent revision, got %d", conflicts)
	}
	check(choice, "machine", "fixture-second-v2")
	check(override, "session", "fixture-first-v2")

	if _, err := accountTx(ctx, svc, func(tx *sql.Tx) (bool, error) {
		return true, svc.DeleteTx(ctx, tx, Model, "codex", second.ID, second.Revision+1)
	}); err != nil {
		t.Fatal(err)
	}
	check(choice, "guest", "")
	actual, err := svc.Selection(ctx, choice)
	if err != nil || actual.Revision != machine.Revision+1 || actual.Mode != ModeGuest {
		t.Fatal(actual, err)
	}
	set(choice, Selection{Mode: ModeInherit, Revision: actual.Revision})
	check(choice, "default", "fixture-first-v2")
	launch, err := svc.ModelConfig(ctx, choice, "/private/session", nil)
	if err != nil || launch.RPCMethod != "account/login/start" || launch.RPCParams["apiKey"] != "fixture-first-v2" ||
		launch.Env["CODEX_HOME"] != "/private/session" {
		t.Fatal("managed Codex login input did not match", err)
	}
	launch, err = svc.ModelConfig(ctx, choice, "/private/session", map[string]string{"OPENAI_API_KEY": "local"})
	if err != nil || launch.Source != "explicit_environment" || len(launch.RPCParams) != 0 {
		t.Fatal("explicit model environment did not win", err)
	}
}

type fixtureRoundTripper func(*http.Request) (*http.Response, error)

func (f fixtureRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGitHubPKCERefreshSingleWriterExpiryAndRelogin(t *testing.T) {
	ctx := t.Context()
	secretPath := filepath.Join(t.TempDir(), "client")
	if err := os.WriteFile(secretPath, []byte("fixture-oauth-client-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	redirect := "https://platform.example" + GitHubCallbackPath
	var challenge string
	rotations := atomic.Int64{}
	exchanges := atomic.Int64{}
	github := &GitHubOAuth{ClientID: "fixture-client", ClientSecretFile: secretPath, RedirectURI: redirect}
	github.client = &http.Client{Transport: fixtureRoundTripper(func(request *http.Request) (*http.Response, error) {
		reply := func(raw string) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(raw))}, nil
		}
		switch request.URL.String() {
		case "https://github.com/login/oauth/access_token":
			if err := request.ParseForm(); err != nil {
				return nil, err
			}
			if request.Form.Get("client_id") != "fixture-client" || request.Form.Get("client_secret") != "fixture-oauth-client-secret" {
				return nil, fmt.Errorf("fixture observed unexpected client authentication")
			}
			if request.Form.Get("grant_type") == "refresh_token" {
				switch rotations.Add(1) {
				case 1:
					if request.Form.Get("refresh_token") != "fixture-refresh-initial" {
						return nil, fmt.Errorf("fixture observed unexpected refresh input")
					}
					return reply(`{"access_token":"fixture-rotated","refresh_token":"fixture-refresh-rotated","token_type":"bearer","scope":"repo,user:email","expires_in":3600}`)
				case 2:
					return reply(`{"error":"bad_refresh_token"}`)
				default:
					return nil, fmt.Errorf("fixture observed duplicate refresh")
				}
			}
			computed := sha256.Sum256([]byte(request.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(computed[:]) != challenge || request.Form.Get("redirect_uri") != redirect ||
				request.Form.Get("code") != "fixture-code" {
				return nil, fmt.Errorf("fixture observed invalid PKCE exchange")
			}
			exchanges.Add(1)
			return reply(`{"access_token":"fixture-initial","refresh_token":"fixture-refresh-initial","token_type":"bearer","scope":"repo,user:email","expires_in":3600}`)
		case "https://api.github.com/user":
			if request.Header.Get("Authorization") != "Bearer fixture-initial" {
				return nil, fmt.Errorf("fixture observed unauthenticated identity lookup")
			}
			return reply(`{"id":42,"login":"fixture-user"}`)
		default:
			return nil, fmt.Errorf("unexpected fixture route")
		}
	})}
	svc := accountFixture(t, github)
	owner := LoginOwner{PrincipalID: "owner"}
	login := func(account Metadata) (Metadata, string) {
		t.Helper()
		input := Mutation{}
		if account.ID == "" {
			input = Mutation{Alias: "git-account", CommitName: "Commit Name"}
		}
		start, err := svc.BeginGitHubLogin(ctx, owner, account.ID, account.Revision, input)
		if err != nil {
			t.Fatal(err)
		}
		authorization, err := url.Parse(start.URL)
		if err != nil || authorization.Host != "github.com" || authorization.Query().Get("code_challenge_method") != "S256" {
			t.Fatal("invalid PKCE authorization URL", err)
		}
		alternate, err := svc.GitHubLogin(start.ID, LoginOwner{PrincipalID: owner.PrincipalID, CredentialID: "alternate"})
		if err != nil || alternate.URL != "" || alternate.Status != "pending" {
			t.Fatal("GitHub authorization URL was shared with an alternate credential", err)
		}
		challenge = authorization.Query().Get("code_challenge")
		state := authorization.Query().Get("state")
		if err := svc.CompleteGitHubLogin(ctx, state, "fixture-code", func(context.Context, *sql.Tx, LoginOwner) error { return nil }); err != nil {
			t.Fatal(err)
		}
		poll, err := svc.GitHubLogin(start.ID, owner)
		if err != nil || poll.Status != "complete" || poll.URL != "" {
			t.Fatal(poll, err)
		}
		m, err := svc.Get(ctx, Git, "github", poll.AccountID)
		if err != nil || m.Identity != "fixture-user" || m.CommitName != "Commit Name" {
			t.Fatal(m, err)
		}
		return m, state
	}
	m, state := login(Metadata{})
	if err := svc.CompleteGitHubLogin(ctx, state, "fixture-code", nil); !errors.Is(err, registry.ErrNotFound) {
		t.Fatal("OAuth callback state was reused", err)
	}
	if _, err := svc.db.DB().ExecContext(ctx, "UPDATE credential_accounts SET expires_at=? WHERE id=?", time.Now().Add(-time.Minute).UnixMilli(), m.ID); err != nil {
		t.Fatal(err)
	}
	choice := Choice{Kind: Git, Provider: "github", AccountID: m.ID}
	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			updated, value, err := svc.Open(ctx, choice)
			if err != nil || updated.Account == nil || updated.Account.Version != m.Version+1 || value.Token != "fixture-rotated" {
				t.Errorf("refresh result did not match, error=%v", err)
			}
		})
	}
	readers.Wait()
	if rotations.Load() != 1 {
		t.Fatalf("performed %d refreshes for the expired version", rotations.Load())
	}
	current, err := svc.Get(ctx, Git, "github", m.ID)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := svc.Reject(ctx, current)
	if !errors.Is(err, ErrReauth) || expired.Status != "reauth_required" {
		t.Fatal(expired, err)
	}
	metadataOnly, err := accountTx(ctx, svc, func(tx *sql.Tx) (Metadata, error) {
		return svc.SaveManualTx(ctx, tx, Git, "github", expired.ID, expired.Revision, Mutation{Alias: "git-relinked", CommitName: "Commit Name"})
	})
	if err != nil || metadataOnly.Ref != expired.Ref || metadataOnly.Status != expired.Status {
		t.Fatal("editing GitHub commit metadata changed the credential", err)
	}
	reconnected, _ := login(metadataOnly)
	if reconnected.Alias != metadataOnly.Alias || reconnected.Version != current.Version+1 || reconnected.Status != "ready" || exchanges.Load() != 2 {
		t.Fatal("OAuth reconnection did not update original account")
	}
}
