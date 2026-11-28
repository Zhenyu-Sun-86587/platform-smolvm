package composio

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
	"sandbox-platform/migrations"
)

type providerFunc func(context.Context, []byte, string, any, any) error

func (f providerFunc) Invoke(ctx context.Context, apiKey []byte, op string, input, output any) error {
	return f(ctx, apiKey, op, input, output)
}

func testService(t *testing.T, provider Provider) *Service {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	store, err := registry.Open(ctx, filepath.Join(dir, "registry.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// The Task registry may already have the numbered migration applied.
	var migrated bool
	if err := store.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master
	    WHERE name='composio_project_secrets')`).Scan(&migrated); err != nil {
		t.Fatal(err)
	}
	if !migrated {
		script, err := migrations.Files.ReadFile("composio.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().ExecContext(ctx, string(script)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO principals(id,username,created_at) VALUES('owner','owner',0),('other','other',0);
	    INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('tpl','tpl',1,'fixture','{}','{}');
	    INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
	    VALUES('m_fixture','fixture','tpl',1,0,'stopped','{}','{}',0)`); err != nil {
		t.Fatal(err)
	}
	return New(store, sealed.New(dir), provider)
}

func testHeaders(key, webhookID string, at time.Time, raw []byte) http.Header {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(webhookID + "." + timestamp + "."))
	_, _ = mac.Write(raw)
	headers := make(http.Header)
	headers.Set("Webhook-Id", webhookID)
	headers.Set("Webhook-Timestamp", timestamp)
	headers.Set("Webhook-Signature", "v0,ignored v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return headers
}

func TestConnectionBindingAndDurableInbox(t *testing.T) {
	ctx := t.Context()
	status := map[string]string{}
	authorizations := map[string]string{}
	upserts := 0
	provider := providerFunc(func(_ context.Context, apiKey []byte, op string, input, output any) error {
		if string(apiKey) != "project-fixture" {
			return errors.New("unexpected project key")
		}
		switch op {
		case "connection.authorize":
			args := input.(map[string]string)
			accountID := "ca_" + args["alias"]
			authorizations[accountID] = args["userID"]
			status[accountID] = "INITIATED"
			*output.(*providerConnection) = providerConnection{
				ID: accountID, RedirectURL: "https://oauth.example.invalid/" + args["alias"],
			}
		case "connection.get":
			id := input.(map[string]string)["id"]
			*output.(*providerConnection) = providerConnection{ID: id, Status: status[id],
				Toolkit: "github", AuthConfigID: "ac_fixture"}
		case "trigger_schema":
			*output.(*TriggerSchema) = TriggerSchema{
				Slug: "GITHUB_COMMIT_EVENT", Toolkit: "github", Version: "fixture",
				Config: json.RawMessage(`{"type":"object","required":["a","c"],"properties":{"a":{"type":"string"},"c":{"type":"string"}}}`),
			}
		case "trigger.upsert":
			upserts++
			wire, err := json.Marshal(input)
			if err != nil {
				return err
			}
			var spec map[string]any
			if err := json.Unmarshal(wire, &spec); err != nil {
				return err
			}
			if spec["connectedAccountID"] != "ca_second" || spec["userID"] != authorizations["ca_second"] {
				return errors.New("trigger selected a different account")
			}
			*output.(*ProviderTrigger) = ProviderTrigger{ID: "ti_fixture", Type: "webhook"}
		default:
			return fmt.Errorf("unexpected SDK operation %q", op)
		}
		return nil
	})
	service := testService(t, provider)
	now := time.Now().Truncate(time.Second)
	service.now = func() time.Time { return now }
	const key = "webhook-fixture"
	if _, err := service.ConfigureProject(ctx, ProjectConfig{APIKey: "project-fixture", WebhookSecret: key}); err != nil {
		t.Fatal(err)
	}

	first, err := service.StartAuthorization(ctx, "owner", "first", Authorization{Toolkit: "github", Alias: "first"})
	if err != nil || first.Status != "pending" || first.RedirectURL == "" {
		t.Fatalf("first authorization: %+v, %v", first, err)
	}
	second, err := service.StartAuthorization(ctx, "owner", "second", Authorization{Toolkit: "github", Alias: "second"})
	if err != nil || second.Status != "pending" || second.ID == first.ID || second.ProviderUserID != first.ProviderUserID {
		t.Fatalf("second authorization: %+v, %v", second, err)
	}
	status["ca_first"], status["ca_second"] = "ACTIVE", "ACTIVE"
	resolved, err := service.ResolveConnection(ctx, "owner", "github", "second")
	if err != nil || resolved.ID != second.ID || resolved.ConnectedAccountID != "ca_second" {
		t.Fatalf("explicit alias: %+v, %v", resolved, err)
	}
	if _, err := service.ResolveConnection(ctx, "other", "github", second.ID); !errors.Is(err, registry.ErrNotFound) {
		t.Fatalf("another principal resolved the connection: %v", err)
	}
	tx, err := service.store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.BindMachineTx(ctx, tx, "owner", "m_fixture", resolved); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BindJob(ctx, "owner", "job", 1, "github", second.ID); err != nil {
		t.Fatal(err)
	}
	spec := TriggerSpec{JobID: "job", JobGeneration: 1, Toolkit: "github", Slug: "GITHUB_COMMIT_EVENT",
		Config: json.RawMessage(`{"a":"b","c":"d"}`)}
	invalid := spec
	invalid.Config = json.RawMessage(`{"a":"b"}`)
	if _, err := service.RegisterTrigger(ctx, "owner", invalid); !errors.Is(err, ErrInvalidToolInput) {
		t.Fatalf("incomplete config reached trigger upsert: %v", err)
	}
	stale := spec
	stale.SchemaHash = strings.Repeat("0", 64)
	if _, err := service.RegisterTrigger(ctx, "owner", stale); !errors.Is(err, ErrToolSchemaChanged) {
		t.Fatalf("stale config schema reached trigger upsert: %v", err)
	}
	if _, err := service.RegisterTrigger(ctx, "owner", spec); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BindJob(ctx, "owner", "job", 2, "github", second.ID); err != nil {
		t.Fatal(err)
	}
	spec.JobGeneration = 2
	spec.Config = json.RawMessage(`{"c":"d","a":"b"}`)
	if _, err := service.RegisterTrigger(ctx, "owner", spec); err != nil || upserts != 1 {
		t.Fatalf("reusing provider trigger: count %d, error %v", upserts, err)
	}

	body := []byte(fmt.Sprintf("{\n  \"id\":\"event-1\",\"timestamp\":%q,\"type\":%q,\"metadata\":{"+
		"\"log_id\":\"log_example\",\"trigger_slug\":%q,\"trigger_id\":\"ti_fixture\",\"connected_account_id\":\"ca_second\","+
		"\"auth_config_id\":\"ac_fixture\",\"user_id\":%q},\"data\":{\"number\":42}}\n",
		now.Format(time.RFC3339), triggerMessage, spec.Slug, second.ProviderUserID))
	headers := testHeaders(key, "message-1", now, body)
	wrong := testHeaders("wrong", "message-1", now, body)
	if _, err := service.ReceiveWebhook(ctx, wrong, body); !errors.Is(err, ErrWebhookSignature) {
		t.Fatalf("wrong key: %v", err)
	}
	if _, err := service.ReceiveWebhook(ctx, headers, []byte(strings.TrimSpace(string(body)))); !errors.Is(err, ErrWebhookSignature) {
		t.Fatalf("changed bytes: %v", err)
	}
	expired := testHeaders(key, "message-1", now.Add(-301*time.Second), body)
	if _, err := service.ReceiveWebhook(ctx, expired, body); !errors.Is(err, ErrWebhookTimestamp) {
		t.Fatalf("out-of-window timestamp: %v", err)
	}
	var sends sync.WaitGroup
	outcomes := make(chan WebhookReceipt, 4)
	for range cap(outcomes) {
		sends.Add(1)
		go func() {
			defer sends.Done()
			outcome, err := service.ReceiveWebhook(ctx, headers, body)
			if err != nil {
				t.Errorf("accept signed event: %v", err)
				return
			}
			outcomes <- outcome
		}()
	}
	sends.Wait()
	close(outcomes)
	inserts := 0
	for outcome := range outcomes {
		if !outcome.Duplicate {
			inserts++
		}
	}
	replay := testHeaders(key, "message-2", now, body)
	if receipt, err := service.ReceiveWebhook(ctx, replay, body); err != nil || !receipt.Duplicate || inserts != 1 {
		t.Fatalf("dedup by event ID: %+v, %d original inserts, %v", receipt, inserts, err)
	}
	deliveries, err := service.PendingDeliveries(ctx, 10)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("durable deliveries: %+v, %v", deliveries, err)
	}
	d := deliveries[0]
	if d.EventID != "event-1" || d.ConnectionID != second.ID || d.JobGeneration != 2 ||
		d.TriggerID != "ti_fixture" || d.ProviderLogID != "log_example" || string(d.Payload) != `{"number":42}` {
		t.Fatalf("wrong delivery: %+v", d)
	}
	for range 2 {
		if err := service.AcknowledgeDelivery(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
	}
	if pending, err := service.PendingDeliveries(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("delivery still pending: %+v, %v", pending, err)
	}

	expiryEvent := []byte(fmt.Sprintf(`{"id":"expire-1","type":%q,"timestamp":%q,"metadata":{},"data":{
	    "id":"ca_second","status":"EXPIRED","user_id":%q,"auth_config":{"id":"ac_fixture"},
	    "state":{"access_token":"do-not-persist"}}}`,
		connectionExpired, now.Format(time.RFC3339), second.ProviderUserID))
	if _, err := service.ReceiveWebhook(ctx, testHeaders(key, "expiry-message", now, expiryEvent), expiryEvent); err != nil {
		t.Fatal(err)
	}
	status["ca_second"] = "EXPIRED"
	bindings, err := service.ListMachineBindings(ctx, "owner", "m_fixture")
	if err != nil || len(bindings) != 1 || bindings[0].Status != "expired" || bindings[0].ConnectionID != second.ID {
		t.Fatalf("expiry not visible on the bound machine: %+v, %v", bindings, err)
	}
	connections, err := service.ListConnections(ctx, "owner", "github")
	if err != nil || len(connections) != 2 || connections[1].Status != "expired" {
		t.Fatalf("expiry not visible at personal entry: %+v, %v", connections, err)
	}
	var stored string
	if err := service.store.ReadDB().QueryRowContext(ctx, `SELECT CAST(body AS TEXT)
	    FROM composio_event_inbox WHERE event_id='expire-1'`).Scan(&stored); err != nil || stored != "{}" {
		t.Fatalf("provider credential state entered the inbox: %q, %v", stored, err)
	}
	status["ca_second"] = "ACTIVE"
	recovered, err := service.ResolveMachineConnection(ctx, "owner", "m_fixture", "github")
	if err != nil || recovered.ID != second.ID || recovered.ConnectedAccountID != second.ConnectedAccountID {
		t.Fatalf("original binding did not recover: %+v, %v", recovered, err)
	}
}

func TestPinnedSDKProjectWebhook(t *testing.T) {
	script := os.Getenv("M06_COMPOSIO_TEST_WORKER")
	if script == "" {
		t.Skip("set M06_COMPOSIO_TEST_WORKER to the installed pinned SDK worker")
	}
	tests := []string{}
	var requestsMu sync.Mutex
	var created bool
	const key = "subscription-key"
	const destination = "https://gateway.example.invalid" + WebhookPath
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestsMu.Lock()
		defer requestsMu.Unlock()
		tests = append(tests, r.Method+" "+r.URL.Path)
		if r.Header.Get("x-api-key") != "project-fixture" {
			t.Error("SDK request lacked the configured project key")
			http.Error(w, "", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		result := map[string]any{"id": "whs_fixture", "webhook_url": destination, "version": "V3",
			"enabled_events": []string{triggerMessage, connectionExpired}}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3.1/webhook_subscriptions":
			items := []any{}
			if created {
				items = append(items, result)
			}
			result = map[string]any{"items": items, "next_cursor": nil, "total_pages": 1}
		case "POST /api/v3.1/webhook_subscriptions", "PATCH /api/v3.1/webhook_subscriptions/whs_fixture":
			var request struct {
				URL     string   `json:"webhook_url"`
				Version string   `json:"version"`
				Events  []string `json:"enabled_events"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
				request.URL != destination || request.Version != "V3" ||
				strings.Join(request.Events, ",") != triggerMessage+","+connectionExpired {
				t.Errorf("SDK subscription body: %+v, %v", request, err)
			}
			if !created {
				result["secret"] = key
			}
			created = true
		case "GET /api/v3.1/webhook_subscriptions/whs_fixture":
			// Updates and subsequent reads can omit the optional signing secret.
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(result)
	}))
	defer upstream.Close()
	service := testService(t, SDKProvider{Node: os.Getenv("M06_COMPOSIO_TEST_NODE"), Script: script, BaseURL: upstream.URL})
	ctx := t.Context()
	if _, err := service.ConfigureProject(ctx, ProjectConfig{APIKey: "project-fixture"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		result, err := service.SetWebhook(ctx, destination)
		if err != nil || result.SubscriptionID != "whs_fixture" || result.WebhookURL != destination ||
			!result.WebhookSecretConfigured {
			t.Fatalf("set project webhook: %+v, %v", result, err)
		}
	}
	var rev int64
	if err := service.store.ReadDB().QueryRowContext(ctx, `SELECT version FROM composio_project_secrets
	    WHERE name='webhook_secret'`).Scan(&rev); err != nil || rev != 1 {
		t.Fatalf("the existing sealed signing key should remain at revision 1: %v, %v", rev, err)
	}
	requestsMu.Lock()
	defer requestsMu.Unlock()
	if len(tests) != 5 {
		t.Fatalf("expected list/create, list/update/retrieve, got %v", tests)
	}
}
