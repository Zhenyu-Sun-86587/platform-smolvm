import assert from "node:assert/strict";
import { createServer } from "node:http";
import { once } from "node:events";
import test from "node:test";
import { Composio } from "@composio/core";
import { toolOperations } from "./catalogue.mjs";

const toolkit = { slug: "github", name: "GitHub", logo: "https://example.test/github.svg" };
const string = { type: "string" };
const integer = { type: "integer" };
const object = (properties, required) => ({ type: "object", properties, required });
const output = object({ data: string, error: string, successful: { type: "boolean" } }, ["data", "successful"]);
const scope = { owner: string, repo: string };
// Field sets reconstructed from the published GitHub toolkit, release 20261116_01.
// https://docs.composio.dev/toolkits/github.md
const listPullRequests = {
  slug: "GITHUB_LIST_PULL_REQUESTS",
  name: "List pull requests",
  toolkit,
  version: "20261116_01",
  input_parameters: object({
    ...scope, base: string, head: string, page: integer, per_page: { ...integer, maximum: 100 },
    state: { enum: ["open", "closed", "all"] },
    sort: { enum: ["created", "updated", "popularity", "long-running"] },
    direction: { enum: ["asc", "desc"] },
  }, ["owner", "repo"]),
  output_parameters: output,
};
const closeIssue = {
  slug: "GITHUB_CLOSE_ISSUE",
  name: "Close an issue",
  toolkit,
  version: "20261116_01",
  input_parameters: object({ ...scope, issue_number: integer, state_reason: { enum: ["completed", "not_planned"] } },
    ["owner", "repo", "issue_number"]),
  output_parameters: output,
};
const commitEvent = {
  slug: "GITHUB_COMMIT_EVENT",
  name: "Commit Event",
  description: "Repository commit event",
  toolkit,
  type: "webhook",
  types: ["webhook"],
  version: "20261116_01",
  config: object(scope, ["owner", "repo"]),
  payload: object({ author: string, id: string, message: string, timestamp: string, url: string },
    ["author", "id", "message", "timestamp", "url"]),
};

test("pinned SDK pages GitHub schemas and executes exactly once on the selected account", async t => {
  process.env.COMPOSIO_DISABLE_TELEMETRY = "true";
  const seen = [];
  const server = createServer(async (req, res) => {
    const url = new URL(req.url, baseURL);
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString()) : undefined;
    seen.push({ path: url.pathname, cursor: url.searchParams.get("cursor"), body, key: req.headers["x-api-key"] });
    const reply = (status, value, headers = {}) => {
      res.writeHead(status, { "Content-Type": "application/json", ...headers });
      res.end(JSON.stringify(value));
    };
    switch (url.pathname) {
      case "/api/v3.1/tools":
        return reply(200, url.searchParams.has("cursor")
          ? { items: [closeIssue], current_page: 2, total_pages: 2, total_items: 2 }
          : { items: [listPullRequests], next_cursor: "second-page", current_page: 1, total_pages: 2, total_items: 2 });
      case "/api/v3.1/tools/GITHUB_LIST_PULL_REQUESTS":
        return reply(200, listPullRequests);
      case "/api/v3.1/triggers_types":
        return reply(200, { items: [commitEvent], total_pages: 1 });
      case "/api/v3.1/triggers_types/GITHUB_COMMIT_EVENT":
        return reply(200, commitEvent);
      case "/api/v3.1/tool_router/session":
      case "/api/v3.1/tool_router/session/trs_fixture":
        return reply(req.method === "POST" ? 201 : 200, {
          session_id: "trs_fixture", mcp: { type: "http", url: baseURL + "/mcp" },
          tool_router_tools: [], config: { user_id: "usr_fixture" },
        });
      case "/api/v3.1/tool_router/session/trs_fixture/execute":
        if (body.tool_slug === closeIssue.slug) {
          return reply(503, { message: "controlled unknown" }, {
            "X-Request-ID": "req_fixture", "X-Composio-Log-ID": "log_fixture",
          });
        }
        return reply(200, { result_type: "completed", data: { data: "[]", successful: true }, error: null, log_id: "log_completed" });
      default:
        return reply(404, { message: "unexpected path" });
    }
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const composio = new Composio({ apiKey: "loopback-fixture-key", baseURL, allowTracking: false, logLevel: "silent" });
  const catalogue = await toolOperations.tool_catalogue(composio, { toolkit: "github" });
  assert.deepEqual(catalogue.tools.map(tool => tool.slug), [listPullRequests.slug, closeIssue.slug]);
  assert.deepEqual(catalogue.tools[0].input_schema.required, ["owner", "repo"]);
  assert.deepEqual(catalogue.tools[0].output_schema, output);
  assert.deepEqual(catalogue.triggers[0].config_schema, commitEvent.config);
  assert.deepEqual(catalogue.triggers[0].payload_schema, commitEvent.payload);
  assert.deepEqual(await toolOperations.trigger_schema(composio, { slug: commitEvent.slug }), catalogue.triggers[0]);
  assert.equal(seen[1].cursor, "second-page");
  assert.equal((await toolOperations.tool_schema(composio, { slug: listPullRequests.slug })).version, "20261116_01");

  const input = { toolkit: "github", slug: closeIssue.slug, user_id: "usr_fixture", connected_account_id: "ca_secondary" };
  const session = await toolOperations.tool_session(composio, input);
  const unknown = await toolOperations.tool_execute(composio, {
    ...input, ...session, arguments: { owner: "example", repo: "fixture", issue_number: 1 },
  });
  assert.deepEqual(unknown, {
    result_type: "unknown", provider_status: 503, provider_request_id: "req_fixture", provider_log_id: "log_fixture",
  });
  const create = seen.find(call => call.path.endsWith("/session"));
  assert.equal(create.body.user_id, input.user_id);
  assert.deepEqual(create.body.connected_accounts, { github: [input.connected_account_id] });
  assert.equal(create.body.instant, false);
  assert.deepEqual(create.body.workbench, { enable: false });
  const dispatched = seen.filter(call => call.path.endsWith("/execute"));
  assert.equal(dispatched.length, 1);
  assert.equal(dispatched[0].body.account, input.connected_account_id);
  assert.ok(seen.every(call => call.key === "loopback-fixture-key"));
});
