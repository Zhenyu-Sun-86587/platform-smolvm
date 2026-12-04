import assert from "node:assert/strict"
import { createHash } from "node:crypto"
import { once } from "node:events"
import { createServer } from "node:http"
import { test } from "node:test"
import { Client } from "../dist/index.js"
import { NodeClient } from "../dist/node.js"
import { ComputerResource } from "../dist/computer.js"
import { fromClaudeComputerCall, fromOpenAIComputerCall, toClaudeComputerResult } from "../dist/computer-models.js"

const fence = { binding_generation: 2, execution_epoch: 4, display_generation: 9 }
const image = { ...fence, format: "png", data: "YQ==", width: 100, height: 50,
  transform: { x: 40, y: 80, width: 200, height: 100, source_width: 400, source_height: 200 } }

test("Desktop socket exchanges its session ticket for an RFB connection", async t => {
  const client = new Client("https://platform.invalid", "token", { fetch: async (url, init) => {
    assert.equal(url.pathname, "/v1/desktop-sessions/viewer/tunnel-tickets")
    assert.equal(init.method, "POST")
    assert.equal(init.headers.get("Authorization"), "Bearer token")
    return Response.json({ ticket: "original" })
  } })
  const socket = Object.assign(new EventTarget(), { close() {} })
  t.mock.method(globalThis, "WebSocket", function connect(url, protocols) {
    assert.equal(url.href, "wss://platform.invalid/v1/desktop-sessions/viewer/tunnel")
    assert.deepEqual(protocols, ["sandbox.rfb.v1", "ticket.original"])
    return socket
  })
  t.after(() => client.close())
  assert.equal(await client.desktopSocket("viewer"), socket)
})

test("Node desktop opens RFB directly on the configured API using the bearer credential", async t => {
  const requests = []
  let peer
  const server = createServer((request, response) => {
    requests.push(request)
    response.writeHead(400).end()
  })
  server.on("upgrade", (request, socket) => {
    requests.push(request)
    peer = socket
    const accept = createHash("sha1")
      .update(request.headers["sec-websocket-key"] + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
      .digest("base64")
    socket.write([
      "HTTP/1.1 101 Switching Protocols", "Connection: Upgrade", "Upgrade: websocket",
      `Sec-WebSocket-Accept: ${accept}`, "Sec-WebSocket-Protocol: sandbox.rfb.v1", "", "",
    ].join("\r\n"))
    socket.write(Buffer.concat([Buffer.from([0x82, 12]), Buffer.from("RFB 003.008\n")]))
  })
  server.listen(0, "127.0.0.1")
  t.after(() => {
    peer?.destroy()
    return new Promise(resolve => server.close(resolve))
  })
  await once(server, "listening")
  const client = new NodeClient("http://127.0.0.1:" + server.address().port, "desktop-token")
  t.after(() => client.close())
  const socket = await client.desktopSocket("viewer", AbortSignal.timeout(5_000))
  socket.binaryType = "arraybuffer"
  const [greeting] = await once(socket, "message", { signal: AbortSignal.timeout(5_000) })
  assert.equal(new TextDecoder().decode(greeting.data), "RFB 003.008\n")
  assert.equal(socket.protocol, "sandbox.rfb.v1")
  const [request] = requests
  assert.equal(requests.length, 1)
  assert.equal(request.url, "/v1/desktop-sessions/viewer/tunnel")
  assert.equal(request.headers.authorization, "Bearer desktop-token")
  assert.equal(request.headers.origin, undefined)
})

test("Computer stops at failed or uncertain input and queries the original action ID", async t => {
  const calls = []
  const client = new Client("https://platform.invalid", "token", { fetch: async (url, init) => {
    calls.push([init.method ?? "GET", url.pathname])
    if (init.method === "POST") {
      const input = JSON.parse(init.body)
      assert.equal(init.headers.get("If-Control-Epoch"), "epoch")
      assert.equal(init.headers.get("Idempotency-Key"), input.action_id)
      assert.equal(input.display_generation, 9)
      if (input.action_id === "unknown") throw new TypeError("response lost")
      return Response.json({ ...fence, action_id: input.action_id,
        status: input.action_id === "failed" ? "failed" : "completed" })
    }
    assert.equal(url.pathname, "/v1/machines/guest/computer/actions/unknown")
    return Response.json({ ...fence, action_id: "unknown", status: "completed" })
  } })
  t.after(() => client.close())
  const computer = new ComputerResource(client)
  function step(id) {
    return { action: { type: "click", x: 10, y: 12 }, options: { intent: { key: id, epoch: "epoch" } } }
  }
  const failed = await computer.sequence("guest", fence, [step("done"), step("failed"), step("skipped")])
  assert.deepEqual(failed.map(step => step.status), ["completed", "failed", "not_run"])
  const unknown = await computer.sequence("guest", fence, [step("unknown"), step("skipped")])
  assert.deepEqual(unknown.map(step => step.status), ["unknown", "not_run"])
  assert.equal((await computer.receipt("guest", unknown[0].actionId)).status, "completed")
  assert.deepEqual(calls.map(call => call[0]), ["POST", "POST", "POST", "GET"])
})

test("Computer model adapters map cropped pixels and surface pending safety checks", () => {
  const call = { type: "computer_call", call_id: "original", status: "completed",
    actions: [{ type: "click", x: 20, y: 10, keys: ["SHIFT"] }] }
  const ready = fromOpenAIComputerCall(call, image)
  assert.deepEqual(ready.steps, [{ action: { type: "click", x: 81, y: 101, button: "left", count: 1, modifiers: ["Shift"] } }])
  const pending = fromOpenAIComputerCall({ ...call, pending_safety_checks: [{ id: "check", code: "custom" }] }, image)
  assert.deepEqual(pending, { status: "approval_required", callId: "original", pendingSafetyChecks: [{ id: "check", code: "custom" }] })
  const claude = fromClaudeComputerCall({ type: "tool_use", id: "tool", name: "zoom", toolset_name: "computer",
    input: { region: [0, 0, 20, 10] } }, image)
  assert.deepEqual(claude.steps[0].capture.crop, { x: 40, y: 80, width: 40, height: 20 })
  const result = toClaudeComputerResult(claude, { screenshot: image })
  assert.equal(result.toolset_name, "computer")
  assert.equal(result.content[0].source.data, "YQ==")
})

test("Files v2 forwards the active desktop session for both drop representations", async t => {
  const uploads = []
  const client = new Client("https://platform.invalid", "token", { fetch: async (url, init) => {
    uploads.push([url.pathname.split("/").at(-1), init.headers.get("X-Desktop-Session")])
    return Response.json({ id: init.headers.get("Idempotency-Key"), state: "completed" })
  } })
  t.after(() => client.close())
  const body = new Blob(["a"])
  const options = { sha256: "a".repeat(64), intent: { key: "id", epoch: "epoch" } }
  await client.fs.write("guest", "/plain", body, options)
  await client.fs.write("guest", "/drop", body, { ...options, desktopSession: "viewer" })
  await client.fs.uploadArchive("guest", "/drop", body, { ...options, desktopSession: "viewer" })
  assert.deepEqual(uploads, [["write", null], ["write", "viewer"], ["archive", "viewer"]])
})
