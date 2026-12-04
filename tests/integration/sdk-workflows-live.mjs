import assert from "node:assert/strict"
import { createHash, randomUUID } from "node:crypto"
import { once } from "node:events"
import { get as httpGet } from "node:http"
import { get as httpsGet } from "node:https"
import { setTimeout as sleep } from "node:timers/promises"
import { BrowserClient, PlatformError } from "../../sdk/typescript/dist/index.js"

const {
  SDK_TEST_ORIGIN: origin, SDK_TEST_TOKEN: token, SDK_TEST_TEMPLATE_ID: template,
  SDK_TEST_SNAPSHOT: snapshot, SDK_TEST_APPS_DOMAIN: domain, SDK_TEST_INGRESS_ORIGIN: ingressOrigin,
} = process.env
assert.ok(origin && token && template && domain && /^[^@]+@[^@]+$/.test(snapshot ?? ""),
  "Set SDK_TEST_ORIGIN, SDK_TEST_TOKEN, SDK_TEST_TEMPLATE_ID, SDK_TEST_APPS_DOMAIN and SDK_TEST_SNAPSHOT (name@snapshot_id)")

const client = new BrowserClient(origin, token)
const suffix = randomUUID().slice(0, 8)
if (ingressOrigin) {
  const endpoint = new URL(ingressOrigin)
  assert.ok(["http:", "https:"].includes(endpoint.protocol) && ["127.0.0.1", "[::1]"].includes(endpoint.hostname), ingressOrigin)
}
const path = "/tmp/sdk-workflow-bytes"
const payload = Buffer.from([0, 115, 100, 107, 255, 10])
const port = 18081
const root = "/tmp/sdk-workflow-web"
const complete = accepted => client.operations.waitSuccess(accepted.operation_id, { timeoutMs: 120_000 })

async function command(machine, argv, options) {
  const started = await client.execs.start(machine, { argv }, options)
  const result = await client.execs.wait(started.exec_id, { timeoutMs: 30_000 })
  const page = await client.execs.readOutput(started.exec_id)
  assert.equal(result.exit_code, 0)
  assert.ok(page.done && !page.gap)
  const stdout = Buffer.concat(page.output.filter(frame => frame.stream === "stdout").map(frame => frame.bytes))
  return { execId: started.exec_id, stdout }
}

async function firstCommand(machine) {
  const intent = await client.intent()
  const ready = await client.machines.waitExecReady(machine, { timeoutMs: 120_000 })
  const { stdout } = await command(machine, ["/usr/bin/printf", "exec-ready"], { intent, revision: ready.revision })
  assert.equal(stdout.toString(), "exec-ready")
  const epoch = ready.binding?.execution_epoch
  assert.ok(epoch > 0)
  return epoch
}

async function readService(address, host, secret, marker) {
  const url = new URL(address)
  assert.equal(url.href, `https://${host}/`)
  const headers = { Authorization: `Bearer ${secret}`, ...(ingressOrigin && { Host: host }) }
  const deadline = Date.now() + 30_000
  const endpoint = ingressOrigin ? new URL(ingressOrigin) : url
  const get = endpoint.protocol === "https:" ? httpsGet : httpGet
  for (;;) {
    const request = get(endpoint, { headers, signal: AbortSignal.timeout(5000) })
    const [response] = await once(request, "response")
    const body = (await Array.fromAsync(response.setEncoding("utf8"))).join("")
    if (![502, 503, 504].includes(response.statusCode) || Date.now() >= deadline) {
      assert.equal(response.statusCode, 200, address)
      assert.equal(body, marker)
      return
    }
    await sleep(250)
  }
}

async function deploy(machine, marker) {
  const { stdout } = await command(machine, [
    "/bin/sh", "-ec", 'mkdir -p "$1"; printf %s "$2" > "$1/index.html"', "sdk-deploy", root, marker,
  ])
  assert.equal(stdout.length, 0)
  await complete(await client.tasks.start(machine, { argv: [
    "/usr/bin/python3", "-m", "http.server", String(port), "--bind", "0.0.0.0", "--directory", root,
  ] }))
  await complete(await client.proxies.create(machine, { name: "web", protocol: "http", guest_port: port }))
  let service
  for await (const item of client.services.list(machine)) {
    if (item.name === "web") {
      service = item
      break
    }
  }
  assert.equal(service?.machine_id, machine)
  const host = `${service.service_id}.${domain}`
  assert.equal(service.public_host, host)
  const address = (await client.machines.get(machine)).web_url
  const grant = await client.issueToken({ label: "SDK scoped tunnel fixture",
    scope: { access: "tunnel", machine_id: machine }, expires_at: new Date(Date.now() + 5 * 60_000).toISOString() })
  try {
    assert.ok(grant.token)
    await readService(`https://${service.public_host}/`, host, grant.token, marker)
    await readService(address, `vm-${machine.slice(2)}.${domain}`, grant.token, marker)
  } finally {
    await client.revokeToken(grant.token_id, grant.revision)
  }
  return address
}

async function stop(machine) {
  const current = await client.machines.get(machine)
  if (current.power_state === "stopped") return current
  const capability = current.capabilities?.["lifecycle.stop"]
  if (capability?.status === "unsupported" && capability.reason_code !== "STOP_BARRIER_UNAVAILABLE") {
    throw new Error(`System stop is unsupported: ${JSON.stringify(capability)}`)
  }
  const ready = await client.machines.waitCapability(machine, "lifecycle.stop", { timeoutMs: 120_000 })
  assert.equal(ready.binding_generation, current.binding_generation)
  assert.equal(ready.binding?.execution_epoch, current.binding?.execution_epoch)
  await complete(await client.machines.power(machine, "stop", { revision: ready.revision, generation: ready.binding_generation }))
  const stopped = await client.machines.get(machine)
  assert.equal(stopped.power_state, "stopped")
  assert.equal(stopped.binding_generation, ready.binding_generation)
  return stopped
}

async function deleteMachine(machine) {
  const stopped = await stop(machine)
  await complete(await client.machines.delete(machine, { revision: stopped.revision, generation: stopped.binding_generation }))
  const tombstone = await client.machines.get(machine)
  assert.equal(tombstone.desired_power, "deleted")
  assert.ok(tombstone.deleted_at)
  for await (const row of client.machines.list()) assert.notEqual(row.machine_id, machine)
}

async function checkMachine(accepted, check) {
  const machine = accepted.machine_id
  let failure
  try {
    await complete(accepted)
    return await check(machine)
  } catch (error) {
    failure = error
    throw error
  } finally {
    try {
      await deleteMachine(machine)
    } catch (error) {
      if (failure) throw new AggregateError([failure, error], `Workflow and cleanup failed for ${machine}`)
      throw error
    }
  }
}

async function freshMachine() {
  const accepted = await client.machines.create({
    ...await client.machines.systemPlacement(), name: `sdk-ts-${suffix}`, template_id: template, start: true,
  })
  const machine = accepted.machine_id
  const execId = await checkMachine(accepted, async () => {
    const boot = await firstCommand(machine)
    await stop(machine)
    await complete(await client.machines.power(machine, "start"))
    const restarted = await firstCommand(machine)
    assert.ok(restarted > boot)
    console.log(`65 TypeScript: first Exec passed on boot epochs ${boot} and ${restarted}`)

    const sha256 = createHash("sha256").update(payload).digest("hex")
    const transfer = await client.fs.write(machine, path, new Blob([payload]), { sha256 })
    assert.equal(transfer.state, "completed")
    assert.equal(transfer.bytes, payload.length)
    assert.equal(transfer.sha256, sha256)
    const file = await client.fs.read(machine, path)
    assert.deepEqual(Buffer.from(await file.arrayBuffer()), payload)
    const output = await command(machine, ["/bin/cat", path])
    assert.deepEqual(output.stdout, payload)
    console.log("58 TypeScript: upload, read, stdout and exit code 0 verified")

    const address = await deploy(machine, `sdk-ts-${suffix}`)
    console.log(`59 TypeScript: service returned deployed bytes at ${address}`)
    return output.execId
  })
  const receipt = await client.execs.wait(execId, { timeoutMs: 10_000 })
  assert.ok(receipt.done)
  assert.equal(receipt.exit_code, 0)
  await assert.rejects(client.execs.start(machine, { argv: ["/bin/true"] }),
    error => error instanceof PlatformError && error.status === 404)
  console.log("60 TypeScript: tombstone, list removal, terminal Exec receipt and new Exec rejection verified")
}

async function previewMachine() {
  const accepted = await client.snapshots.restore(snapshot, `sdk-ts-preview-${suffix}`)
  const address = await checkMachine(accepted, async machine => {
    await firstCommand(machine)
    return deploy(machine, `sdk-ts-preview-${suffix}`)
  })
  console.log(`79 TypeScript: fixed snapshot ${snapshot}, first Exec, served bytes at ${address}, then deleted`)
}

try {
  await freshMachine()
  await previewMachine()
} finally {
  client.close()
}
