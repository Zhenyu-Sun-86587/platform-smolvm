import assert from "node:assert/strict"
import { test } from "node:test"
import { BrowserClient, PlatformError, UnknownWriteError, createDeviceExchangeProof } from "@sandbox-platform/client/browser"
import { GuestClient, GuestLocalBridgeResource, NodeClient } from "@sandbox-platform/client/node"

const syntheticOrigin = "https://platform.invalid"
const intent = { epoch: "fixture-epoch", key: "fixture-intent" }

for (const Client of [BrowserClient, NodeClient]) {
  test(`${Client.name} exposes registered domain resources through the shared transport`, async t => {
    const steps = [
      ["GET", "/v1/account/config", undefined, { default_zone: null, placement: { workers: [], route_domains: [] } }],
      ["GET", "/v1/system/metrics", undefined, { scope: "worker", availability: "partial", platform: {} }],
      ["GET", "/v1/machines/vm_fixture/metrics", undefined, { scope: "machine", availability: "unavailable", platform: {} }],
      ["GET", "/v1/machines/vm_fixture/credential-account-selections/git/github", undefined,
        { mode: "inherit", revision: 0, effective: { source: "guest" } }],
      ["PUT", "/v1/machines/vm_fixture/credential-account-selections/git/github",
        { mode: "guest", revision: 0 }, { mode: "guest", revision: 1 }],
      ["GET", "/v1/credential-accounts/git/github/capabilities", undefined,
        { browser_login: "configuration_required", reason_code: "ACCOUNT_CONFIGURATION_REQUIRED" }],
      ["GET", "/v1/integrations/composio/project", undefined,
        { api_key_configured: false, webhook_secret_configured: false }],
      ["POST", "/v1/integrations/composio/tools/SYNTHETIC/execute",
        { toolkit: "fixture", connection: "fixture-connection", arguments: { item: "fixture" } },
        { id: intent.key, state: "unknown", effect: "unknown" }],
      ["GET", "/v1/machines/vm_fixture/environment/host-bound-trust", undefined,
        { status: "trust_required", machine_revision: 4, execution_epoch: 5 }],
      ["POST", "/v1/machines/vm_fixture/environment/host-bound-trust",
        { install_ca: true, expected_execution_epoch: 5 }, { status: "installed", execution_epoch: 5, ca_sha256: "digest" }, 4],
      ["PUT", "/v1/environment/secret/unattached/KEY",
        { value: "synthetic", domains: ["synthetic.invalid"], version: 1 },
        { revision: 6, kind: "secret", name: "KEY", scope: "unattached", version: 2, status: "set" }, 5],
      ["PUT", "/v1/machines/vm_fixture/networks", { networks: ["configured"] },
        { policy_revision: 10, applied_revision: 9, status: "pending" }, 9],
      ["GET", "/v1/machines/vm_fixture/egress-allowlist", undefined,
        { available: true, entries: ["203.0.113.9"], revision: 8 }],
      ["GET", "/v1/machines/vm_fixture/egress-allowlist", undefined,
        { available: true, entries: ["203.0.113.9"], revision: 8 }],
      ["PUT", "/v1/machines/vm_fixture/egress-allowlist", { entries: ["none"] },
        { operation_id: "op_egress" }, 8, 202],
      ["PUT", "/v1/machines/vm_fixture/ingress/settings", { bot_protection: "sleep_only" },
        { error: { code: "CAPABILITY_NOT_VERIFIED", effect: "none" } }, 4, 409],
      ["POST", "/v1/machines/vm_fixture/migrations", { mode: "cold", target_worker_id: "worker_fixture" },
        { operation_id: "op_migration", state: "queued" }, 4, 202],
      ["GET", "/v1/machines/vm_fixture/migrations/op_migration", undefined, { phase: "preparing", connections: "reconnect" }],
      ["POST", "/v1/operations/op_migration/reconcile", {}, { operation_id: "op_migration", state: "observing" }, 2],
      ["POST", "/v1/machines/vm_fixture/snapshots",
        { name: "snapshot", capture_mode: "vm", purpose: "clone", managed_automations: true, expected_generation: 2 },
        { operation_id: "op_capture", state: "queued" }, 4, 202],
      ["POST", "/v1/restores", { from_snapshot: "snapshot@fixed", name: "child", managed_automations: true },
        { operation_id: "op_restore", state: "queued" }, undefined, 202],
      ["POST", "/v1/machines/vm_fixture/automations/run",
        { entry_path: "/root/example.run.ts", request_id: intent.key, expected_generation: 2 },
        new Response("{", { status: 202, headers: { Location: "/v1/automation-runs/arun_fixture" } }), 4],
      ["GET", "/v1/automation-runs/arun_fixture", undefined, { id: "arun_fixture", state: "exited" }],
      ["GET", "/v1/automation-runs/arun_fixture/logs?stream=stderr&offset=4&limit=3&generation=2&task_id=task_fixture",
        undefined, { data_base64: "b2s=", start: 4, end: 6, next: 6, complete: true, gap: false, generation: 2, task_id: "task_fixture" }],
      ["GET", "/v1/machines/vm_fixture/storage", undefined, {
        backend: "bucket", bucket_supported: true, status: "active", durability: "remote_committed", unsynced: false,
        remote_ref: { closure_digest: "digest", bundle_digest: "bundle", reader_id: "reader", disk_generations: ["root", "data"] },
      }],
      ["GET", "/v1/machines/vm_fixture/files/v2/read?path_bytes=L2Qv%2Fw%3D%3D&view=saved&view_id=view_fixture&offset=4&length=2",
        undefined, new Response("ok")],
    ]
    const client = new Client(syntheticOrigin, "fixture-token", { fetch: async (url, init) => {
      assert.equal(url.origin, syntheticOrigin)
      assert.equal(init.headers.get("Authorization"), "Bearer fixture-token")
      const step = steps.shift()
      assert.ok(step, `unexpected request ${url}`)
      const [method, path, body, response, revision, status = 200] = step
      assert.equal(init.method ?? "GET", method)
      assert.equal(url.pathname + url.search, path)
      if (body !== undefined) {
        assert.equal(init.headers.get("If-Control-Epoch"), intent.epoch)
        assert.equal(init.headers.get("Idempotency-Key"), intent.key)
        assert.equal(init.headers.get("If-Match"), revision ? `"${revision}"` : null)
        assert.deepEqual(JSON.parse(init.body), body)
      }
      return response instanceof Response ? response : Response.json(response, { status })
    } })
    t.after(() => client.close())

    assert.match(client.machines.suggestName(), /^[a-z]+-[a-z]+$/)
    assert.deepEqual((await client.regions.list()).route_domains, [])
    assert.equal((await client.account.usage()).scope, "worker")
    assert.equal((await client.machines.usage("vm_fixture")).availability, "unavailable")
    const accounts = client.credentialAccounts
    assert.equal((await accounts.getSelection("git", "github", "vm_fixture")).effective.source, "guest")
    const selection = await accounts.setSelection("git", "github", { mode: "guest", revision: 0 }, { machineId: "vm_fixture", intent })
    assert.deepEqual(selection, { mode: "guest", revision: 1 })
    assert.equal((await accounts.capabilities("git", "github")).browser_login, "configuration_required")
    assert.equal((await client.integrations.project()).api_key_configured, false)
    const execution = await client.integrations.execute("fixture", "SYNTHETIC", "fixture-connection", { item: "fixture" }, { intent })
    assert.deepEqual(execution, { id: intent.key, state: "unknown", effect: "unknown" })
    const trust = await client.environment.hostBoundTrust("vm_fixture")
    assert.equal((await client.environment.installHostBoundTrust("vm_fixture", trust.execution_epoch,
      { revision: trust.machine_revision, intent })).status, "installed")
    assert.equal((await client.secrets.set("unattached", "KEY", "synthetic", { version: 1, revision: 5,
      domains: ["synthetic.invalid"], intent })).version, 2)
    assert.equal((await client.machines.networks.replaceMembership("vm_fixture", ["configured"], { revision: 9, intent })).status, "pending")
    assert.deepEqual((await client.machines.getEgressAllow("vm_fixture")).entries, ["203.0.113.9"])
    assert.equal((await client.machines.setEgressAllow("vm_fixture", ["none"], { intent })).operation_id, "op_egress")
    await assert.rejects(client.machines.setBotProtection("vm_fixture", "sleep_only", { revision: 4, intent }),
      error => error instanceof PlatformError && error.code === "CAPABILITY_NOT_VERIFIED")
    const options = { intent, revision: 4, generation: 2 }
    const submitted = await client.machines.migrations.start("vm_fixture", { target_worker_id: "worker_fixture" }, options)
    assert.equal((await client.migrations.get("vm_fixture", submitted.operation_id)).phase, "preparing")
    assert.equal((await client.migrations.reconcile(submitted.operation_id, { intent, revision: 2 })).operation_id,
      submitted.operation_id)
    await client.snapshots.create("vm_fixture", "snapshot", { ...options, managedAutomations: true })
    await client.snapshots.restore("snapshot@fixed", "child", { intent, managedAutomations: true })
    let runId
    await assert.rejects(client.automations.start("vm_fixture", { entry_path: "/root/example.run.ts" }, options), error => {
      assert.ok(error instanceof UnknownWriteError)
      assert.deepEqual(error.intent, intent)
      runId = error.runId
      assert.equal(runId, "arun_fixture")
      return true
    })
    assert.equal((await client.automations.getRun(runId)).state, "exited")
    const log = await client.automations.runLogs(runId, { stream: "stderr", offset: 4, limit: 3, generation: 2, taskId: "task_fixture" })
    assert.equal(new TextDecoder().decode(log.bytes), "ok")
    assert.deepEqual((await client.machineStorage.get("vm_fixture")).remote_ref.disk_generations, ["root", "data"])
    const captured = await client.fs.read("vm_fixture", Uint8Array.of(47, 100, 47, 255), {
      view: "saved", viewId: "view_fixture", offset: 4, length: 2,
    })
    assert.equal(await captured.text(), "ok")
    assert.equal(steps.length, 0)
  })
}

test("Node Guest bridge and scoped v2 file, task cancellation and read-only renewal", async t => {
  const scopes = []
  const steps = []
  let attempts = 0
  const guest = new GuestClient({ wire: async (url, init) => {
    const headers = new Headers(init.headers)
    if (url.pathname === "/v1/guest/credential") {
      assert.equal(headers.get("Authorization"), null)
      scopes.push(JSON.parse(init.body))
      return Response.json({ token: "sbg_" + "X".repeat(43), expires_at: new Date(Date.now() + 60000).toISOString() })
    }
    if (url.pathname === "/v1/control") {
      assert.equal(headers.get("Authorization"), null)
      return Response.json({ control_epoch: intent.epoch })
    }
    steps.push([url.pathname, init.method ?? "GET"])
    assert.match(headers.get("Authorization"), /^Bearer sbg_/)
    assert.equal(headers.get("X-Guest-Bridge-Grant"), null)
    assert.equal(headers.get("X-Guest-Target-Machine"), null)
    if (url.pathname === "/v1/guest/local-bridge/devices") {
      if (attempts++ === 0) return new Response(null, { status: 401 })
      return Response.json({ devices: [], source_binding: "unbound" })
    }
    if (url.pathname.endsWith("/transfers/file_fixture")) {
      assert.equal(headers.get("If-Control-Epoch"), "fixture-epoch")
      return Response.json({ id: "file_fixture", state: "cancelled" })
    }
    if (url.pathname === "/v1/tasks/task_fixture/cancel") {
      assert.deepEqual(JSON.parse(init.body), { grace_seconds: 0 })
      assert.equal(headers.get("If-Match"), '"4"')
      return Response.json({ operation_id: "op_fixture" }, { status: 202 })
    }
    throw new Error(`unexpected Guest request ${url}`)
  } })
  t.after(() => guest.close())
  assert.ok(guest.localBridge instanceof GuestLocalBridgeResource)
  assert.equal((await guest.localBridge.devices()).source_binding, "unbound")
  assert.equal((await guest.fs.cancel("vm_fixture", "file_fixture")).state, "cancelled")
  assert.equal((await guest.cancelGuestTask("vm_fixture", "task_fixture", 0, { revision: 4, intent })).operation_id, "op_fixture")
  assert.deepEqual(scopes, [
    { action: "local_bridge.read" }, { action: "local_bridge.read" },
    { action: "machine.files", target_machine_id: "vm_fixture" },
    { action: "machine.task", target_machine_id: "vm_fixture" },
  ])
  assert.deepEqual(steps.map(([, method]) => method), ["GET", "GET", "DELETE", "POST"])
})

test("device proof generates the wire challenge using Web Crypto", async () => {
  const { proof, challenge } = await createDeviceExchangeProof()
  assert.match(proof, /^[A-Za-z0-9_-]{43}$/)
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(proof))
  assert.equal(challenge, Buffer.from(digest).toString("hex"))
})

test("device decisions use the owner session and translate action names into API states", async t => {
  const actions = ["approved", "denied"]
  const client = new BrowserClient(syntheticOrigin, undefined, { fetch: async (url, init) => {
    assert.equal(init.headers.get("Authorization"), null)
    if (url.pathname === "/v1/control") {
      return Response.json({ control_epoch: intent.epoch, csrf_token: "fixture-csrf" })
    }
    assert.equal(url.pathname, "/v1/auth/device-authorizations/da_fixture/decision")
    assert.equal(init.headers.get("X-CSRF-Token"), "fixture-csrf")
    assert.equal(init.headers.get("Idempotency-Key"), intent.key)
    const decision = actions.shift()
    assert.deepEqual(JSON.parse(init.body), { user_code: "ABCDE-FGHIJ", decision })
    return Response.json({ state: decision })
  } })
  t.after(() => client.close())
  await client.control()
  assert.equal((await client.devices.decide("da_fixture", "ABCDE-FGHIJ", "approve", { intent })).state, "approved")
  assert.equal((await client.devices.decide("da_fixture", "ABCDE-FGHIJ", "deny", { intent })).state, "denied")
  assert.deepEqual(actions, [])
})
