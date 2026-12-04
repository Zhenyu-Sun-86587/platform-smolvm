import assert from "node:assert/strict"
import { test } from "node:test"
import { BrowserClient } from "@sandbox-platform/client/browser"

test("Machine Exec and SSH waits use their own conditions", async t => {
  const calls = []
  const client = new BrowserClient("https://platform.invalid", "token", { fetch: async (url, init) => {
    calls.push(url.pathname + url.search)
    if (url.pathname.endsWith("/wait")) {
      return Response.json({ machine_id: "vm", ready: false, binding: { execution_epoch: 9 } })
    }
    assert.equal(init.headers.get("If-Match"), '"4"')
    assert.deepEqual(JSON.parse(init.body), { argv: ["/bin/true"] })
    return Response.json({ exec_id: "first" }, { status: 201 })
  } })
  t.after(() => client.close())
  const updates = []
  assert.equal((await client.machines.waitExecReady("vm", { onUpdate: vm => updates.push(vm.binding.execution_epoch) })).ready, false)
  assert.equal((await client.execs.start("vm", { argv: ["/bin/true"] },
    { revision: 4, intent: { epoch: "epoch", key: "first-exec" } })).exec_id, "first")
  assert.equal((await client.machines.waitSSHReady("vm")).binding.execution_epoch, 9)
  assert.equal((await client.machines.waitCapability("vm", "lifecycle.stop")).binding.execution_epoch, 9)
  assert.deepEqual(updates, [9])
  assert.deepEqual(calls, ["/v1/machines/vm/wait?until=exec", "/v1/machines/vm/execs", "/v1/machines/vm/wait?until=ssh",
    "/v1/machines/vm/wait?until=capability&capability=lifecycle.stop"])
})
