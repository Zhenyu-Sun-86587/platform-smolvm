package composio

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	"sandbox-platform/migrations"
)

const githubTestTool = "GITHUB_LIST_PULL_REQUESTS"

type fixtureToolProvider struct {
	calls         int
	account       string
	job           string
	generation    int64
	beforeSession func() error
}

func (p *fixtureToolProvider) ResolveConnection(_ context.Context, _, toolkit, selector string) (Connection, error) {
	if selector != "secondary" {
		return Connection{}, registry.ErrNotFound
	}
	return Connection{ID: "appconn_secondary", Toolkit: toolkit, ProviderUserID: "usr_fixture", ConnectedAccountID: "ca_secondary"}, nil
}

func (p *fixtureToolProvider) ResolveJobConnection(ctx context.Context, user, job string, generation int64, toolkit string) (Connection, error) {
	p.job, p.generation = job, generation
	return p.ResolveConnection(ctx, user, toolkit, "secondary")
}

func (p *fixtureToolProvider) Invoke(_ context.Context, operation string, input, result any) error {
	var data string
	switch operation {
	case "tool_schema":
		data = `{"slug":"GITHUB_LIST_PULL_REQUESTS","name":"List pull requests","toolkit":"github","version":"20261116_01","input_schema":{"type":"object","required":["owner","repo"],"properties":{"owner":{"type":"string"},"repo":{"type":"string"},"state":{"enum":["open","closed","all"]},"per_page":{"type":"integer","maximum":100}}}}`
	case "tool_session":
		if p.beforeSession != nil {
			if err := p.beforeSession(); err != nil {
				return err
			}
		}
		data = `{"session_id":"trs_fixture"}`
	case "tool_execute":
		p.calls++
		p.account, _ = input.(map[string]any)["connected_account_id"].(string)
		data = `{"result_type":"unknown","provider_status":503,"provider_log_id":"log_fixture","provider_request_id":"req_fixture"}`
	default:
		return registry.ErrNotFound
	}
	return json.Unmarshal([]byte(data), result)
}

func TestToolExecutionReservesIntentAndRetainsUnknownProviderReferences(t *testing.T) {
	ctx := context.Background()
	store, err := registry.Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, schema := range []struct{ table, file string }{
		{"composio_job_bindings", "composio.sql"},
		{"composio_tool_executions", "composio_tool_calls.sql"},
	} {
		var exists bool
		if err := store.DB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name=?)", schema.table).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			migration, err := migrations.Files.ReadFile(schema.file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB().ExecContext(ctx, string(migration)); err != nil {
				t.Fatal(err)
			}
		}
	}
	owner, err := auth.New(store).Bootstrap(ctx, "owner", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	control, err := store.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}

	provider := &fixtureToolProvider{}
	tools := NewToolService(store, provider, 1)
	call := ToolCall{Toolkit: "github", Connection: "secondary"}
	intent := registry.MutationRequest{
		PrincipalID: owner.ID, Epoch: control.ControlEpoch, Scope: "POST /tools/execute",
	}
	execute := func(key, args string) ToolExecution {
		t.Helper()
		call.Arguments = json.RawMessage(args)
		intent.Key = key
		intent.Request, err = json.Marshal(call)
		if err != nil {
			t.Fatal(err)
		}
		result, err := tools.Execute(ctx, intent, githubTestTool, call)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	invalid := execute("invalid_input_key", `{"repo":"fixture","state":"new"}`)
	if invalid.State != "not_dispatched" || invalid.Code != "COMPOSIO_INVALID_ARGUMENTS" || provider.calls != 0 {
		t.Fatalf("invalid request reached the provider: %+v (calls %d)", invalid, provider.calls)
	}
	const writeArgs = `{"owner":"fixture","repo":"fixture","state":"open"}`
	result := execute("outcome_unknown_key", writeArgs)
	if result.State != "unknown" || result.Effect != "unknown" ||
		result.ProviderSessionID != "trs_fixture" || result.ProviderLogID != "log_fixture" || result.ProviderRequestID != "req_fixture" ||
		provider.calls != 1 || provider.account != "ca_secondary" {
		t.Fatalf("incorrect selected account or provider tracking: %+v (calls %d, account %q)", result, provider.calls, provider.account)
	}
	if replay := execute("outcome_unknown_key", writeArgs); replay.ID != result.ID || replay.State != result.State || provider.calls != 1 {
		t.Fatalf("replay dispatched a second call: %+v (calls %d)", replay, provider.calls)
	}
	job := JobToolScope{PrincipalID: owner.ID, ControlEpoch: control.ControlEpoch, JobID: "job_fixture", Generation: 2, InvocationID: "job_invocation_key"}
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO composio_connections
		(id,principal_id,provider_user_id,toolkit,alias,status,connected_account_id,authorize_key,authorize_request,expires_at,updated_at)
		VALUES ('appconn_secondary',?,'usr_fixture','github','secondary','active','ca_secondary','test','{}',0,0)`, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO composio_job_bindings
		(principal_id,job_id,toolkit,job_generation,connection_id) VALUES (?,?,'github',?,'appconn_secondary')`,
		owner.ID, job.JobID, job.Generation); err != nil {
		t.Fatal(err)
	}
	bound, err := tools.ExecuteJobTool(ctx, job, "github", githubTestTool, "", json.RawMessage(writeArgs))
	if err != nil || bound.State != "unknown" || provider.job != job.JobID || provider.generation != job.Generation || provider.calls != 2 {
		t.Fatalf("job invocation failed to resolve committed generation: %+v, %v", bound, err)
	}
	provider.beforeSession = func() error {
		_, err := store.DB().ExecContext(ctx, `UPDATE composio_job_bindings SET job_generation=3 WHERE job_id=?`, job.JobID)
		return err
	}
	job.InvocationID = "job_generation_raced"
	fenced, err := tools.ExecuteJobTool(ctx, job, "github", githubTestTool, "", json.RawMessage(writeArgs))
	if err != nil || fenced.State != "not_dispatched" || fenced.Code != "GENERATION_CONFLICT" || provider.calls != 2 {
		t.Fatalf("job was dispatched after binding generation changed: %+v, %v", fenced, err)
	}
	if _, err := store.DB().ExecContext(ctx, "UPDATE composio_tool_executions SET state='preparing',effect='none',updated_at=? WHERE id=?",
		time.Now().Add(-3*time.Minute).UnixMilli(), invalid.ID); err != nil {
		t.Fatal(err)
	}
	stale, err := tools.Execution(ctx, owner.ID, invalid.ID)
	if err != nil || stale.State != "not_dispatched" || stale.Code != "COMPOSIO_PREPARATION_INTERRUPTED" {
		t.Fatalf("interrupted preparation lookup returned %+v, %v", stale, err)
	}
}

func TestTypeScriptGenerationPreservesSchemaConstraints(t *testing.T) {
	catalogue := Catalogue{SDKVersion: SDKVersion, Toolkit: "github",
		Tools: []ToolSchema{{Slug: githubTestTool, Toolkit: "github", Version: "20261116_01", Input: json.RawMessage(`{
			"type":"object","required":["owner","repo"],"properties":{
				"owner":{"type":"string"},"repo":{"type":"string"},
				"selection":{"$ref":"#/$defs/Selection"},
				"labels":{"type":"array","items":{"anyOf":[{"type":"string"},{"type":"integer"}]}}
			},"$defs":{"Selection":{"enum":["open","closed","all"]}}
		}`)}},
		Triggers: []TriggerSchema{{Slug: "GITHUB_COMMIT_EVENT", Toolkit: "github", Config: json.RawMessage(`{"type":"object","required":["repo"],"properties":{"repo":{"type":"string"}}}`)}},
	}
	if err := catalogue.version(); err != nil {
		t.Fatal(err)
	}
	generated := catalogue.TypeScript()
	for _, want := range []string{
		"listPullRequestsOutput = unknown", `"owner": string`, `"repo": string`,
		`"selection"?: listPullRequestsInputRef1`, `("open" | "closed" | "all")`,
		`"labels"?: Array<(string | number)>`,
		"function commitEvent(config: commitEventConfig, handler: Handler<commitEventPayload>): R",
	} {
		if !strings.Contains(generated, want) {
			t.Errorf("missing %q in generated module\n%s", want, generated)
		}
	}
}
