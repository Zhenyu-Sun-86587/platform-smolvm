import assert from "node:assert/strict"
import { test } from "node:test"
import { BrowserClient, PlatformError } from "@sandbox-platform/client/browser"

test("Machine labels support AND selectors across pages and conditional add/remove", async t => {
  const selectors = ["env=preview", "gpu"]
  const labels = { keep: "yes", obsolete: "yes" }
  let revision = 1
  const client = new BrowserClient("https://platform.invalid", "token", { fetch: async (url, init) => {
    const params = url.searchParams
    if (url.pathname === "/v1/machines") {
      assert.deepEqual(params.getAll("label"), selectors)
      assert.equal(params.get("limit"), "1")
      const cursor = params.get("cursor") ?? ""
      assert.ok(["", "first"].includes(cursor))
      return Response.json({ items: [{ machine_id: cursor ? "second" : "first" }], next_cursor: cursor ? "" : "first" })
    }
    if (url.pathname === "/v1/machines/first") return Response.json({ machine_id: "first", labels })
    assert.equal(url.pathname, "/v1/machines/first/labels")
    if (init.method === "PATCH") {
      assert.equal(init.headers.get("If-Control-Epoch"), "epoch")
      const body = JSON.parse(init.body)
      switch (init.headers.get("Idempotency-Key")) {
        case "set-label":
          assert.deepEqual(body, { set: { env: "preview" }, expected_revision: 1 })
          Object.assign(labels, body.set)
          break
        case "stale-label":
          assert.deepEqual(body, { remove: ["obsolete"], expected_revision: 1 })
          return Response.json({ error: { code: "REVISION_CONFLICT" } }, { status: 409 })
        case "remove-label":
          assert.deepEqual(body, { remove: ["obsolete"], expected_hash: "hash-2" })
          delete labels.obsolete
          break
        default:
          assert.fail("unexpected mutation")
      }
      revision++
    }
    return Response.json({ labels, revision, hash: `hash-${revision}` })
  } })
  t.after(() => client.close())
  const ids = []
  for await (const vm of client.machines.list({ labels: selectors, limit: 1 })) ids.push(vm.machine_id)
  assert.deepEqual(ids, ["first", "second"])
  const first = await client.machines.listPage({ labels: selectors, limit: 1 })
  const second = await client.machines.listPage({ labels: selectors, limit: 1, cursor: first.next_cursor })
  assert.equal(second.items[0].machine_id, "second")
  const write = key => ({ intent: { epoch: "epoch", key } })
  const previous = await client.machines.getLabels("first")
  const changed = await client.machines.addLabels("first", { env: "preview" },
    { expected_revision: previous.revision }, write("set-label"))
  await assert.rejects(client.machines.removeLabels("first", ["obsolete"],
    { expected_revision: previous.revision }, write("stale-label")),
  error => error instanceof PlatformError && error.status === 409 && error.code === "REVISION_CONFLICT")
  await client.machines.removeLabels("first", ["obsolete"], { expected_hash: changed.hash }, write("remove-label"))
  assert.deepEqual((await client.machines.get("first")).labels, { keep: "yes", env: "preview" })
})
