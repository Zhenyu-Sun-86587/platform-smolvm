import assert from "node:assert/strict"
import { mkdtemp, readFile, readdir, rm, writeFile } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import { BrowserClient, OperationError, UnknownWriteError, WaitTimeoutError } from "@sandbox-platform/client/browser"
import { GuestClient, NodeClient } from "@sandbox-platform/client/node"

const origin = "https://platform.invalid"
const encode = new TextEncoder()
const decode = new TextDecoder()
const receipt = (id, state, effect, extra = {}) => ({
  operation_id: id, kind: "create", revision: 1, stage: state, state, effect, ...extra,
})
const json = (data, init) => Response.json(data, init)
async function collect(iterable) {
  const result = []
  for await (const item of iterable) result.push(item)
  return result
}

test("browser wait, paginated output and write receipt recovery", async t => {
  const writes = []
  const taskReads = []
  let events = 0
  const client = new BrowserClient(origin, "token", { fetch: async (url, init) => {
    assert.equal(url.origin, origin)
    assert.equal(init.headers.get("Authorization"), "Bearer token")
    if (url.pathname === "/v1/machines" && init.method === "POST") {
      const request = [init.headers.get("If-Control-Epoch"), init.headers.get("Idempotency-Key"), init.body]
      writes.push(request)
      if (writes.length === 1) return new Response('{"operation_id":"op_1"', {
        status: 202, headers: { Location: "/v1/operations/op_1", "Content-Type": "application/json" },
      })
      return json(receipt("op_1", "succeeded", "applied"))
    }
    if (url.pathname === "/v1/machines") {
      const cursor = url.searchParams.get("cursor")
      return json(cursor ? { items: ["second"] } : { items: ["first"], next_cursor: "page-two" })
    }
    if (url.pathname === "/v1/operations/op_1") return json(receipt("op_1", "failed", "partial", { children: [{ state: "failed" }] }))
    if (url.pathname === "/v1/operations/op_running") return json(receipt("op_running", "observing", "none"))
    if (url.pathname === "/v1/tasks/task_1/output") {
      const offset = Number(url.searchParams.get("offset"))
      taskReads.push(offset)
      if (taskReads.length === 2) throw new TypeError("disconnected")
      return offset === 2 ? json({ start: 2, end: 3, next: 3, gap: false, complete: true, data_base64: "Yw==" })
        : json({ start: 0, end: 2, next: 2, gap: false, complete: false, data_base64: "YWI=" })
    }
    if (url.pathname === "/v1/events") {
      assert.equal(init.headers.get("Last-Event-ID"), events ? "epoch:1" : null)
      const event = id => `id: epoch:${id}\nevent: operation\ndata: {"seq":${id}}\n\n`
      return new Response(events++ ? event(1) + event(2) : event(1))
    }
    throw new Error("Unexpected path " + url)
  } })
  t.after(() => client.close())

  const intent = { key: "original", epoch: "epoch" }
  await assert.rejects(client.machines.create({ name: "vm" }, { intent }), error => {
    assert.ok(error instanceof UnknownWriteError)
    assert.equal(error.operationId, "op_1")
    assert.equal(error.retry, "poll_operation")
    assert.deepEqual(error.intent, intent)
    return true
  })
  await client.machines.create({ name: "vm" }, { intent })
  assert.deepEqual(writes[0], writes[1])
  assert.equal((await client.waitOperation("op_1")).state, "failed")
  await assert.rejects(client.operations.waitSuccess("op_1"), error => {
    assert.ok(error instanceof OperationError)
    assert.equal(error.operation.children.length, 1)
    return true
  })
  await assert.rejects(client.operations.wait("op_running", { timeoutMs: 10 }), WaitTimeoutError)
  const stop = new AbortController()
  const reason = new Error("local stop")
  const waiting = client.operations.wait("op_running", { signal: stop.signal })
  stop.abort(reason)
  await assert.rejects(waiting, error => error === reason)
  assert.deepEqual(await collect(client.machines.list()), ["first", "second"])
  const chunks = await collect(client.tasks.output("task_1"))
  assert.deepEqual(chunks.map(page => decode.decode(page.bytes)), ["ab", "c"])
  assert.deepEqual(taskReads, [0, 2, 2])
  const replay = await collect(client.followEvents({ reconnectDelayMs: 0, until: e => e.data.seq === 2 }))
  assert.deepEqual(replay.map(e => e.id), ["epoch:1", "epoch:2"])
})

test("Node files stream to an atomic destination and retain the original upload", async t => {
  const tmp = await mkdtemp(join(tmpdir(), "sandbox-node-test-"))
  t.after(() => rm(tmp, { recursive: true, force: true }))
  const fn = join(tmp, "sample")
  await writeFile(fn, "initial")
  let fail = true
  const uploads = []
  const client = new NodeClient(origin, undefined, { fetch: async (url, init) => {
    assert.equal(url.searchParams.get("path"), "/workspace/sample")
    if (init.method === "PUT") {
      uploads.push({ body: await init.body.text(), key: init.headers.get("Idempotency-Key"), revision: init.headers.get("If-Match") })
      if (uploads.length === 1) throw new TypeError("response lost")
      return json({ upload_id: "upload_1", state: "uploaded" })
    }
    if (!fail) return new Response("result")
    return new Response(new ReadableStream({
      start(stream) { stream.enqueue(encode.encode("partial")) },
      pull(stream) { stream.error(new TypeError("interrupted")) },
    }))
  } })
  t.after(() => client.close())
  const intent = { key: "original-upload", epoch: "epoch" }
  try {
    await client.uploadFromPath("vm", "/workspace/sample", fn, { intent, revision: 4 })
    assert.fail("write should surface an unknown outcome")
  } catch (error) {
    assert.ok(error instanceof UnknownWriteError)
    assert.equal(error.revision, 4)
    assert.equal((await error.retryOriginal()).upload_id, "upload_1")
  }
  assert.deepEqual(uploads, [
    { body: "initial", key: intent.key, revision: '"4"' },
    { body: "initial", key: intent.key, revision: '"4"' },
  ])
  await assert.rejects(client.downloadToPath("vm", "/workspace/sample", fn), /interrupted/)
  assert.equal(await readFile(fn, "utf8"), "initial")
  assert.deepEqual(await readdir(tmp), ["sample"])
  fail = false
  const range = await client.files.read("vm", "/workspace/sample", { offset: 3, length: 3 })
  assert.deepEqual([decode.decode(range.bytes), range.complete, range.nextOffset], ["ult", true, 6])
  await client.downloadToPath("vm", "/workspace/sample", fn)
  assert.equal(await readFile(fn, "utf8"), "result")
})

test("Guest identity refreshes safe observations once and leaves writes for receipt recovery", async t => {
  let issued = 0
  const writes = []
  const client = new GuestClient({ wire: async (url, init) => {
    assert.equal(url.origin, "http://guest-relay")
    const headers = new Headers(init.headers)
    if (url.pathname === "/v1/guest/identity") {
      assert.equal(headers.has("Authorization"), false)
      return json({ version: 1, machine_id: "vm_guest", execution_epoch: 2 })
    }
    if (url.pathname === "/v1/guest/credential") {
      assert.equal(headers.has("Authorization"), false)
      assert.ok(JSON.parse(init.body).action)
      return json({ token: "sbg_" + String(++issued).repeat(43), expires_at: new Date(Date.now() + 60000).toISOString() })
    }
    if (url.pathname === "/v1/machines/vm_guest") {
      if (headers.get("Authorization") === "Bearer sbg_" + "1".repeat(43)) {
        return json({ error: { code: "UNAUTHENTICATED" } }, { status: 401 })
      }
      assert.equal(headers.get("Authorization"), "Bearer sbg_" + "2".repeat(43))
      return json({ machine_id: "vm_guest", revision: 7 })
    }
    if (url.pathname === "/v1/machines" && init.method === "POST") {
      writes.push(headers.get("Idempotency-Key"))
      return json({ error: { code: "UNAUTHENTICATED" } }, { status: 401 })
    }
    if (url.pathname === "/v1/guest/operation") {
      assert.equal(headers.has("Authorization"), false)
      assert.equal(headers.get("Idempotency-Key"), "guest-create")
      assert.equal(url.searchParams.get("method"), "POST")
      assert.equal(url.searchParams.get("path"), "/v1/machines")
      return json(receipt("guest_op", "succeeded", "applied"))
    }
    throw new Error("Unexpected path " + url)
  } })
  t.after(() => client.close())
  assert.equal((await client.identity()).machine_id, "vm_guest")
  assert.equal((await client.machines.get("vm_guest")).revision, 7)
  const intent = { epoch: "guest-epoch", key: "guest-create" }
  await assert.rejects(client.create("new", { intent }), { code: "UNAUTHENTICATED" })
  assert.deepEqual(writes, [intent.key])
  assert.equal(issued, 3)
  assert.equal((await client.recoverOperation("POST", "machines", intent)).operation_id, "guest_op")
})
