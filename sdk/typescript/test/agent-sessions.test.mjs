import assert from "node:assert/strict"
import { test } from "node:test"
import { BrowserClient } from "@sandbox-platform/client/browser"

test("starts an available session and recovers accepted writes without resubmitting", async t => {
  const starts = [], messages = [], closes = [], events = []
  const receipt = { operation_id: "op_start", state: "succeeded", effect: "applied" }
  let started = false
  const session = () => ({ session_id: "session", operation_id: receipt.operation_id, machine_id: "child",
    state: started ? "idle" : "starting" })
  const client = new BrowserClient("https://platform.invalid", "auth", { fetch: async (url, init) => {
    const body = init.body ? JSON.parse(init.body) : {}
    const path = `${init.method ?? "GET"} ${url.pathname}`
    switch (path) {
      case "GET /v1/control": return Response.json({ control_epoch: "test" })
      case "POST /v1/machines/child/agents":
        starts.push(body.request_id)
        if (body.request_id === "recover") throw new TypeError("lost start response")
        return Response.json(receipt)
      case "GET /v1/machines/child/agents/by-request/recover":
      case "GET /v1/machines/child/agents/by-request/run":
      case "GET /v1/machines/child/agents/by-request/keep":
      case "GET /v1/agents/session": return Response.json(session())
      case "GET /v1/operations/op_start/wait":
        started = true
        return Response.json(receipt)
      case "POST /v1/agents/session/messages":
        messages.push(body)
        if (body.request_id === "now") throw new TypeError("lost message response")
        return Response.json({ request_id: body.request_id, delivery: "started" })
      case "GET /v1/agents/session/requests/now":
        return Response.json({ request_id: "now", delivery: "joined", target_turn_id: "turn" })
      case "GET /v1/agents/session/requests/work":
        return Response.json({ request_id: "work", delivery: "started", target_turn_id: "turn" })
      case "GET /v1/agents/session/turns/turn":
        return Response.json({ turn_id: "turn", finish_reason: "done", last_reply: "complete" })
      case "POST /v1/agents/session/close":
        closes.push(body.when_done)
        return Response.json(session())
      case "GET /v1/agents/session/events": {
        const seq = Number(url.searchParams.get("after_seq"))
        events.push(seq)
        return Response.json({ items: [{ seq: seq + 1, type: "turn.finished" }], next_after_seq: seq + 1, complete: true })
      }
      case "GET /v1/agent-runs":
        assert.equal(url.searchParams.get("machine_id"), "child")
        assert.equal(url.searchParams.get("session_id"), "session")
        assert.equal(url.searchParams.get("since"), "2026-12-04T00:00:00.000Z")
        return Response.json({ items: [{ session_id: "session", turn_id: "turn" }] })
      default: assert.fail(`Unexpected ${path}`)
    }
  } })
  t.after(() => client.close())
  const agent = client.agents
  const options = { revision: 2, generation: 3 }
  const operation = await agent.startOperation("child", { harness: "codex", request_id: "receipt" }, options)
  assert.equal(operation.operation_id, "op_start")
  assert.equal(started, false)
  assert.deepEqual(await agent.start("child", { harness: "codex", request_id: "recover" }, options), session())
  assert.equal(started, true)
  assert.equal((await agent.send("session", { input: "A correction", when: "now", request_id: "now" })).delivery, "joined")
  assert.equal(messages[0].when, "now")
  const reused = await agent.run("child", { input: "Continue", request_id: "work" }, { sessionId: "session" })
  assert.deepEqual([reused.reply, reused.reason, reused.kept], ["complete", "done", true])
  assert.deepEqual(closes, [])
  const fresh = await agent.run("child", { input: "Do work", request_id: "work" }, { ...options, start: { harness: "codex", request_id: "run" } })
  assert.equal(fresh.kept, false)
  assert.deepEqual(closes, [true])
  const kept = await agent.run("child", { input: "Keep it", request_id: "work" },
    { ...options, keep: true, start: { harness: "codex", request_id: "keep" } })
  assert.equal(kept.kept, true)
  assert.deepEqual(closes, [true])
  assert.deepEqual(starts, ["receipt", "recover", "run", "keep"])
  assert.equal(messages.filter(message => message.request_id === "now").length, 1)
  const watch = await Array.fromAsync(agent.watch("session", { afterSeq: 9 }))
  assert.deepEqual(watch.map(event => event.seq), [10])
  assert.deepEqual(events, [9])
  const history = await Array.fromAsync(agent.history({ machineId: "child", sessionId: "session", since: new Date("2026-12-04T00:00:00Z") }))
  assert.deepEqual(history.map(item => item.turn_id), ["turn"])
})

test("cancel a reused session's own request without closing or interrupting joined work", async t => {
  const cancelled = new AbortController()
  const reason = new Error("stop observing")
  const paths = []
  const client = new BrowserClient("https://platform.invalid", "auth", { fetch: async (url, init) => {
    const path = `${init.method ?? "GET"} ${url.pathname}`
    paths.push(path)
    switch (path) {
      case "GET /v1/control": return Response.json({ control_epoch: "test" })
      case "GET /v1/agents/reused": return Response.json({ session_id: "reused", machine_id: "child", state: "running" })
      case "POST /v1/agents/reused/messages": return Response.json({ request_id: "request", delivery: "joined" })
      case "GET /v1/agents/reused/requests/request":
        cancelled.abort(reason)
        return Response.json({ message_id: "msg", delivery: "joined" })
      default: assert.fail(`Unexpected ${path}`)
    }
  } })
  t.after(() => client.close())
  await assert.rejects(client.agents.run("child", { input: "Correct", request_id: "request" },
    { sessionId: "reused", signal: cancelled.signal }), error => error === reason)
  assert.equal(paths.filter(path => path.endsWith("/requests/request")).length, 2)
  assert.ok(!paths.some(path => /\/(interrupt|close)$/.test(path)))
})


test("Boxd agent interrupt defaults to the current turn and can clear the queue", async t => {
  const calls = []
  const client = new BrowserClient("https://platform.invalid", "auth", { fetch: async (url, init) => {
    if (url.pathname === "/v1/control") return Response.json({ control_epoch: "test" })
    assert.equal(url.pathname, "/v1/agents/session/interrupt")
    assert.equal(init.method, "POST")
    calls.push(JSON.parse(init.body))
    return Response.json({ session_id: "session" })
  } })
  t.after(() => client.close())
  await client.agents.interrupt("session")
  await client.agents.interrupt("session", { turn_id: "turn" })
  await client.agents.interrupt("session", { clear_queue: true })
  assert.deepEqual(calls, [{}, { turn_id: "turn" }, { clear_queue: true }])
})

test("Boxd watch reconnects by sequence, reports retention gaps and closes the stream", async t => {
  const cursors = [], gaps = []
  let cancelled = false
  let drop
  const encoder = new TextEncoder()
  const client = new BrowserClient("https://platform.invalid", "auth", { fetch: async (url, init) => {
    assert.equal(new Headers(init.headers).get("Accept"), "application/x-ndjson")
    const after = Number(url.searchParams.get("after_seq"))
    cursors.push(after)
    return new Response(new ReadableStream({
      start(controller) {
        const page = after === 1
          ? { gap: true, resume_after_seq: 3, items: [{ seq: 4, type: "message.delta" }], next_after_seq: 4 }
          : { items: [{ seq: 4, type: "message.delta" }, { seq: 5, type: "turn.finished" }], next_after_seq: 5 }
        const data = JSON.stringify(page) + "\n"
        controller.enqueue(encoder.encode(data.slice(0, 12)))
        controller.enqueue(encoder.encode(data.slice(12)))
        if (after === 1) drop = () => controller.error(new TypeError("connection reset"))
      },
      cancel() { cancelled = true },
    }), { headers: { "Content-Type": "application/x-ndjson" } })
  } })
  t.after(() => client.close())
  const events = []
  for await (const event of client.agents.watch("session", { afterSeq: 1, onGap: resume => gaps.push(resume) })) {
    events.push(event.seq)
    if (event.seq === 4) drop()
    if (event.seq === 5) break
  }
  assert.deepEqual(cursors, [1, 4])
  assert.deepEqual(gaps, [3])
  assert.deepEqual(events, [4, 5])
  assert.ok(cancelled)
})

test("Boxd SDK subscription authorization uses the provider's actual flow", async t => {
  let polls = 0
  const client = new BrowserClient("https://platform.invalid", "auth", { fetch: async (url, init) => {
    if (url.pathname === "/v1/control") return Response.json({ control_epoch: "test" })
    const [, , , provider, action] = url.pathname.split("/")
    if (!provider) return Response.json({ items: [{ provider: "claude-code", connected: true }] })
    const input = JSON.parse(init.body)
    if (action === "start") {
      assert.equal(input.method, provider === "codex" ? "device_code" : "oauth_pkce")
      return Response.json({ provider, flow_id: "flow" })
    }
    if (action === "poll") {
      assert.equal(input.flow_id, "flow")
      if (++polls === 1) return Response.json({ status: "pending", interval: 1 }, { status: 202 })
      return Response.json({ connected: true })
    }
    if (action === "complete") {
      assert.deepEqual(input, { flow_id: "flow", code: "fixture" })
      return Response.json({ connected: true })
    }
    assert.equal(init.method, "DELETE")
    return Response.json({ disconnected: true })
  } })
  t.after(() => client.close())
  const agents = client.agents
  for (const provider of ["codex", "claude", "antigravity"]) {
    const flow = await agents.startLogin(provider)
    assert.equal(flow.flow_id, "flow")
    assert.equal(flow.provider, provider === "claude" ? "claude-code" : provider)
  }
  assert.equal((await agents.waitForLogin("codex", "flow")).connected, true)
  assert.equal(polls, 2)
  for (const provider of ["claude", "antigravity"]) {
    assert.equal((await agents.completeLogin(provider, "flow", "fixture")).connected, true)
  }
  assert.equal((await agents.getLogin("claude")).connected, true)
  assert.equal((await agents.logout("claude")).disconnected, true)
})

test("Multi-account agent login management and per-machine replacement", async t => {
  const client = new BrowserClient("https://platform.invalid", "auth", { fetch: async (url, init) => {
    const method = init.method ?? "GET"
    const body = init.body ? JSON.parse(String(init.body)) : undefined
    switch (method + " " + url.pathname) {
      case "GET /v1/control": return Response.json({ control_epoch: "fixture" })
      case "GET /v1/agent-accounts": return Response.json({ items: [{ provider: "codex", connected: true, account_count: 2 }] })
      case "POST /v1/agent-accounts/codex/complete":
        assert.equal(body.method, "import")
        assert.equal(body.label, "Work")
        return Response.json({ provider: "codex", connected: true, account_count: 2 })
      case "PATCH /v1/agent-accounts/codex/agacct_2":
        assert.deepEqual(body, { label: "Team", is_default: true })
        return Response.json({ provider: "codex", connected: true, default_account_id: "agacct_2" })
      case "POST /v1/agent-accounts/codex/agacct_2/sync":
        assert.deepEqual(body, { machine_ids: ["m_1"], assign: true })
        return Response.json({ provider: "codex", account_id: "agacct_2", results: [{ machine_id: "m_1", synced: true }] })
      case "GET /v1/machines/m_1/agent-auth":
        return Response.json({ machine_id: "m_1", items: [{ provider: "codex", assignment_mode: "account", assigned_account_id: "agacct_2", synced: true }] })
      case "PUT /v1/machines/m_1/agent-auth/codex":
        assert.deepEqual(body, { mode: "account", account_id: "agacct_2", sync: true })
        return Response.json({ machine_id: "m_1", items: [{ provider: "codex", assignment_mode: "account", assigned_account_id: "agacct_2", synced: true }] })
      case "POST /v1/machines/m_1/agent-auth/sync":
        assert.deepEqual(body, { provider: "claude-code", account_id: "agacct_c1" })
        return Response.json({ machine_id: "m_1", items: [{ provider: "claude-code", synced: true }] })
      case "DELETE /v1/agent-accounts/codex/agacct_2":
        return Response.json({ provider: "codex", account_id: "agacct_2", disconnected: true })
      default:
        assert.fail(`Unexpected ${method} ${url.pathname}`)
    }
  } })
  t.after(() => client.close())
  const agents = client.agents
  assert.equal((await agents.listLogins()).items[0].account_count, 2)
  assert.equal((await agents.importLogin("codex", { credentialsJson: { access_token: "tok" }, label: "Work" })).account_count, 2)
  assert.equal((await agents.updateLoginAccount("codex", "agacct_2", { label: "Team", isDefault: true })).default_account_id, "agacct_2")
  assert.equal((await agents.deployLoginAccount("codex", "agacct_2", { machineIds: ["m_1"], assign: true })).results[0].synced, true)
  assert.equal((await agents.getMachineAuth("m_1")).items[0].assigned_account_id, "agacct_2")
  assert.equal((await agents.assignMachineAuth("m_1", "codex", { accountId: "agacct_2" })).items[0].synced, true)
  assert.equal((await agents.syncMachineAuth("m_1", { provider: "claude", accountId: "agacct_c1" })).items[0].synced, true)
  assert.equal((await agents.logout("codex", { accountId: "agacct_2" })).disconnected, true)
})

test("Boxd watch exposes terminal authorization failure without reconnecting", async t => {
  let calls = 0
  const client = new BrowserClient("https://platform.invalid", "auth", { fetch: async () => {
    calls++
    return new Response([
      JSON.stringify({ items: [{ seq: 1 }], next_after_seq: 1 }),
      JSON.stringify({ error: { status: 401, code: "UNAUTHENTICATED", message: "revoked" }, next_after_seq: 1 }),
      "",
    ].join("\n"), { headers: { "Content-Type": "application/x-ndjson" } })
  } })
  t.after(() => client.close())
  const stream = client.agents.watch("session")
  assert.equal((await stream.next()).value.seq, 1)
  await assert.rejects(stream.next(), { status: 401, code: "UNAUTHENTICATED" })
  assert.equal(calls, 1)
})

test("Boxd run calls onEvent for the queued turn before returning its result", async t => {
  const cursors = [], seen = []
  const client = new BrowserClient("https://platform.invalid", "auth", { fetch: async (url, init) => {
    switch ((init.method ?? "GET") + " " + url.pathname) {
      case "GET /v1/control": return Response.json({ control_epoch: "fixture" })
      case "GET /v1/agents/session": return Response.json({ machine_id: "machine", state: "running", last_seq: 10 })
      case "POST /v1/agents/session/messages": return Response.json({ request_id: "work", delivery: "queued" })
      case "GET /v1/agents/session/requests/work":
        return Response.json({ request_id: "work", delivery: "started", target_turn_id: "ours" })
      case "GET /v1/agents/session/turns/ours":
        return Response.json(seen.includes("turn.finished")
          ? { turn_id: "ours", finish_reason: "done", last_reply: "answer" }
          : { turn_id: "ours" })
      case "GET /v1/agents/session/events": {
        assert.equal(new Headers(init.headers).get("Accept"), "application/x-ndjson")
        const after = Number(url.searchParams.get("after_seq"))
        cursors.push(after)
        const items = after === 10 ? [
          { seq: 11, turn_id: "theirs", type: "turn.finished" },
          { seq: 12, turn_id: "ours", type: "turn.started" },
        ] : [
          { seq: 13, turn_id: "ours", type: "message.delta" },
          { seq: 14, turn_id: "ours", type: "turn.finished" },
        ]
        if (after === 12) assert.deepEqual(seen, ["turn.started"])
        return new Response(JSON.stringify({ items, next_after_seq: items.at(-1).seq }) + "\n",
          { headers: { "Content-Type": "application/x-ndjson" } })
      }
      default: assert.fail(`Unexpected ${init.method} ${url.pathname}`)
    }
  } })
  t.after(() => client.close())
  const result = await client.agents.run("machine", { input: "work", request_id: "work" }, {
    sessionId: "session", onEvent: async event => { seen.push(event.type) },
  })
  assert.deepEqual(cursors, [10, 12])
  assert.deepEqual(seen, ["turn.started", "message.delta", "turn.finished"])
  assert.deepEqual([result.turn.turn_id, result.reason, result.reply], ["ours", "done", "answer"])
})
