import assert from "node:assert/strict"
import { test } from "node:test"
import { BrowserClient, GuestSelfDeleteUnknownError } from "@sandbox-platform/client/browser"
import { GuestClient } from "@sandbox-platform/client/node"

const operation = { operation_id: "op_original", machine_id: "m_guest", kind: "delete", state: "queued" }
const terminal = { ...operation, state: "succeeded", effect: "applied" }
const mutation = { epoch: "original-epoch", key: "original-key" }
const expected = { machine_id: "m_guest", control_epoch: mutation.epoch, idempotency_key: mutation.key }
const token = "sbg_" + "A".repeat(43)
const location = "/v1/operations/" + operation.operation_id

for (const outcome of ["accepted", "disconnected", "unknown-effect", "truncated-body"]) {
  test(`attested self-delete ${outcome} and original authenticated operation lookup`, async t => {
    let writes = 0
    const guest = new GuestClient({ wire: async (url, init) => {
      const headers = new Headers(init.headers)
      if (url.pathname === "/v1/guest/identity") {
        assert.equal(headers.get("Authorization"), null)
        return Response.json({ machine_id: expected.machine_id })
      }
      if (url.pathname === "/v1/guest/credential") {
        assert.equal(headers.get("Authorization"), null)
        assert.deepEqual(JSON.parse(init.body), { action: "machine.delete", target_machine_id: expected.machine_id })
        return Response.json({ token, expires_at: new Date(Date.now() + 60000).toISOString() })
      }
      assert.equal(url.pathname, "/v1/guest/self-delete")
      writes++
      assert.equal(init.method, "POST")
      assert.equal(headers.get("Authorization"), `Bearer ${token}`)
      assert.equal(headers.get("X-Guest-Target-Machine"), null)
      assert.equal(headers.get("If-Control-Epoch"), expected.control_epoch)
      assert.equal(headers.get("Idempotency-Key"), expected.idempotency_key)
      assert.deepEqual(JSON.parse(init.body), { confirm: "current" })
      if (outcome === "disconnected") throw new TypeError("Guest disconnected")
      if (outcome === "unknown-effect") return Response.json({ error: {
        code: "OUTCOME_UNKNOWN", effect: "unknown", operation_id: operation.operation_id, retry: "poll_operation",
      } }, { status: 409 })
      if (outcome === "truncated-body") return new Response("{", { status: 202, headers: { Location: location } })
      return Response.json(operation, { status: 202, headers: { Location: location } })
    } })
    t.after(() => guest.close())
    const receipt = await guest.prepareSelfDelete({ intent: mutation })
    assert.deepEqual(receipt, expected)
    await assert.rejects(guest.deleteSelf({ confirm: "", receipt }), /requires explicit confirmation/)
    assert.equal(writes, 0)
    const result = guest.deleteSelf({ confirm: "current", receipt })
    if (outcome === "accepted") assert.deepEqual(await result, operation)
    else await assert.rejects(result, error => {
      assert.ok(error instanceof GuestSelfDeleteUnknownError)
      assert.deepEqual(error.receipt, receipt)
      assert.equal(error.operationId, outcome === "disconnected" ? undefined : operation.operation_id)
      assert.equal(error.retryOriginal, undefined)
      return true
    })
    assert.equal(writes, 1)
    const management = new BrowserClient("https://platform.invalid", "owner-key", { fetch: async (url, init) => {
      assert.equal(init.method ?? "GET", "GET")
      assert.equal(init.headers.get("Authorization"), "Bearer owner-key")
      if (url.pathname === location) return Response.json(terminal)
      assert.equal(url.pathname, `/v1/machines/${expected.machine_id}/guest-self-delete-operation`)
      assert.equal(init.headers.get("If-Control-Epoch"), receipt.control_epoch)
      assert.equal(init.headers.get("Idempotency-Key"), receipt.idempotency_key)
      return Response.json(operation)
    } })
    t.after(() => management.close())
    const original = await management.operations.guestSelfDelete(receipt)
    assert.deepEqual(original, operation)
    assert.deepEqual(await management.operations.get(original.operation_id), terminal)
  })
}

test("personal account resource uses management identity and its device SSH key", async t => {
  const key = { id: "key_device", public_key: "ssh-key", device_id: "dev_current", revision: 1 }
  const account = { principal_id: "p_current", username: "owner", device_id: key.device_id, can_link_ssh_key: true }
  const config = { default_template_id: null, default_zone: null, requires_template: true }
  const client = new BrowserClient("https://platform.invalid", "device-key", { fetch: async (url, init) => {
    assert.equal(init.headers.get("Authorization"), "Bearer device-key")
    if (url.pathname === "/v1/account") return Response.json(account)
    if (url.pathname === "/v1/account/config") return Response.json(config)
    assert.equal(url.pathname, "/v1/account/ssh-key")
    if (init.method === "PUT") {
      assert.deepEqual(JSON.parse(init.body), { public_key: key.public_key })
      assert.equal(init.headers.get("If-Control-Epoch"), mutation.epoch)
      assert.equal(init.headers.get("Idempotency-Key"), mutation.key)
    } else assert.equal(init.method ?? "GET", "GET")
    return Response.json(key)
  } })
  t.after(() => client.close())
  assert.deepEqual(await client.account.get(), account)
  assert.deepEqual(await client.account.config(), config)
  assert.deepEqual(await client.account.linkSshKey(key.public_key, { intent: mutation }), key)
  assert.deepEqual(await client.account.sshKey(), key)
})
