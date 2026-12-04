import assert from "node:assert/strict"
import { execFile, spawn } from "node:child_process"
import { createHash } from "node:crypto"
import { createServer } from "node:http"
import { once } from "node:events"
import { copyFile, mkdtemp, rm, writeFile } from "node:fs/promises"
import { join } from "node:path"
import { createInterface } from "node:readline"
import { test } from "node:test"
import { fileURLToPath } from "node:url"
import { promisify } from "node:util"
import { BrowserClient } from "@sandbox-platform/client/browser"
import worker from "../examples/cloudflare-worker/worker.mjs"

const workerd = process.env.SDK_TEST_WORKERD

test("Browser transport rejects redirects without following them", async t => {
  const client = new BrowserClient("https://platform.invalid", "token", { fetch: async (_url, init) => {
    assert.equal(init.redirect, "manual")
    return Response.redirect("https://other.invalid/", 307)
  } })
  t.after(() => client.close())
  await assert.rejects(client.machines.get("vm"), /unexpected redirect/)
})

async function workerAddress(t, vars, { allow = "127.0.0.1/32", ca } = {}) {
  const directory = await mkdtemp(fileURLToPath(new URL("../.workerd-test-", import.meta.url)))
  let child
  t.after(async () => {
    if (child?.pid && child.exitCode === null && child.signalCode === null) {
      const exited = once(child, "exit")
      child.kill()
      await exited
    }
    await rm(directory, { recursive: true, force: true })
  })
  const script = fileURLToPath(new URL("../examples/cloudflare-worker/worker.mjs", import.meta.url))
  const bundle = join(directory, "worker.mjs")
  await promisify(execFile)(process.env.WORKERD_ESBUILD ?? "esbuild",
    [script, "--bundle", "--format=esm", "--platform=browser", `--outfile=${bundle}`])
  const config = join(directory, "worker.capnp")
  const bindings = Object.entries(vars).map(([name, value]) =>
    `(name = ${JSON.stringify(name)}, text = ${JSON.stringify(value)})`)
  if (ca) await copyFile(ca, join(directory, "ca.pem"))
  await writeFile(config, `using Workerd = import "/workerd/workerd.capnp";
const config :Workerd.Config = (
  services = [
    (name = "worker", worker = (
      compatibilityDate = "2026-12-02",
      modules = [(name = "worker.mjs", esModule = embed "worker.mjs")],
      bindings = [${bindings.join(", ")}],
    )),
    (name = "internet", network = (
      allow = [${JSON.stringify(allow)}],
      tlsOptions = (trustBrowserCas = true${ca ? ', trustedCertificates = [embed "ca.pem"]' : ""}),
    )),
  ],
  sockets = [(name = "http", address = "127.0.0.1:0", http = (), service = "worker")],
);`, { mode: 0o600 })
  child = spawn(workerd, ["serve", config, "--control-fd", "3"],
  { stdio: ["ignore", "ignore", "pipe", "pipe"] })
  const lines = createInterface({ input: child.stdio[3] })
  let stderr = ""
  child.stderr.setEncoding("utf8").on("data", chunk => {
    stderr += chunk
    t.diagnostic(chunk.trim())
  })
  try {
    const [line] = await Promise.race([
      once(lines, "line", { signal: AbortSignal.timeout(10_000) }),
      once(child, "exit").then(([code]) => { throw new Error(`workerd exited with status ${code}: ${stderr}`) }),
    ])
    return `http://127.0.0.1:${JSON.parse(line).port}/`
  } finally {
    lines.close()
  }
}

async function checkWorker(t, remote, mode = "success") {
  const marker = Buffer.from("worker-sdk-smoke")
  const output = { exec_id: "exec", done: true, exit_code: 0, next: marker.length, end: marker.length,
    output: [{ stream: "stdout", data: marker.toString("base64") }] }
  const stopUnsupported = { status: "unsupported", supported: false,
    reason_code: mode === "unsupported" ? "RUNTIME_EXT_REQUIRED" : "STOP_BARRIER_UNAVAILABLE" }
  const stopSupported = { status: "supported", supported: true }
  const machine = { machine_id: "vm", revision: 3, binding_generation: 2, power_state: "running",
    binding: { runtime_instance_id: "system-fixture", execution_epoch: 1 },
    capabilities: { "lifecycle.stop": stopUnsupported } }
  let uploaded
  const routes = []
  const server = createServer(async (req, res) => {
    try {
      assert.equal(req.headers.authorization, "Bearer platform-token")
      const url = new URL(req.url, "http://localhost")
      const route = `${req.method} ${url.pathname}`
      let data
      if (req.method !== "GET") {
        assert.equal(req.headers["if-control-epoch"], "epoch")
        assert.ok(req.headers["idempotency-key"])
        const chunks = []
        for await (const chunk of req) chunks.push(chunk)
        data = Buffer.concat(chunks)
      }
      const json = (value) => {
        res.setHeader("Content-Type", "application/json")
        res.end(JSON.stringify(value))
      }
      if (route !== "GET /v1/control") routes.push(route)
      switch (route) {
        case "GET /v1/control": return json({ control_epoch: "epoch" })
        case "GET /v1/runtime-profiles": {
          const cursor = url.searchParams.get("cursor") ?? ""
          if (!cursor) return json({
            items: [{ runtime_instance_id: "oci-fixture", capabilities: { "boot.oci": { supported: true } } }],
            next_cursor: "oci-fixture",
          })
          if (cursor === "oci-fixture") return json({
            items: [{ runtime_instance_id: "system-fixture", worker_id: "local-worker",
              capabilities: { "boot.system": { supported: true } } }],
            next_cursor: remote ? "system-fixture" : "",
          })
          assert.equal(cursor, "system-fixture")
          return json({ items: [{ runtime_instance_id: "remote-fixture", worker_id: "enrolled-worker",
            capabilities: { "boot.system": { status: "supported" } } }] })
        }
        case "POST /v1/machines": {
          const body = JSON.parse(data)
          assert.match(body.name, /^sdk-worker-/)
          assert.equal(body.template_id, "t_system")
          assert.equal(body.start, true)
          assert.equal(body.boot_mode, "system")
          assert.equal(body.runtime_instance_id, remote ? undefined : "system-fixture")
          assert.deepEqual(body.placement, remote ? { mode: "auto" } : undefined)
          return json({ machine_id: "vm", operation_id: "create" })
        }
        case "GET /v1/operations/create/wait":
          return json({ machine_id: "vm", state: "succeeded" })
        case "GET /v1/operations/delete/wait":
          Object.assign(machine, { desired_power: "deleted", deleted_at: "2026-12-04T00:00:00Z" })
          return json({ machine_id: "vm", state: "succeeded" })
        case "GET /v1/operations/stop/wait":
          machine.power_state = "stopped"
          machine.revision++
          return json({ machine_id: "vm", state: "succeeded" })
        case "GET /v1/machines/vm": return json(machine)
        case "GET /v1/machines/vm/wait": {
          if (url.searchParams.get("until") === "capability") {
            assert.equal(url.searchParams.get("capability"), "lifecycle.stop")
            assert.notEqual(mode, "unsupported")
            machine.capabilities["lifecycle.stop"] = stopSupported
            machine.revision++
          } else {
            assert.equal(url.searchParams.get("until"), "exec")
          }
          return json(machine)
        }
        case "PUT /v1/machines/vm/files/v2/write":
          assert.equal(url.searchParams.get("path"), "/tmp/worker-sdk-smoke")
          assert.equal(req.headers["x-content-sha256"], createHash("sha256").update(marker).digest("hex"))
          assert.equal(req.headers["x-file-size"], String(marker.length))
          assert.deepEqual(data, marker)
          if (mode === "both") {
            res.statusCode = 409
            return json({ error: { code: "FILES_UNAVAILABLE", message: "The fixture rejected file access", request_id: "write" } })
          }
          uploaded = data
          return json({ id: "upload", state: "completed", bytes: data.length,
            sha256: req.headers["x-content-sha256"] })
        case "GET /v1/machines/vm/files/v2/read":
          assert.equal(url.searchParams.get("path"), "/tmp/worker-sdk-smoke")
          return res.end(uploaded)
        case "POST /v1/machines/vm/execs":
          assert.equal(req.headers["if-match"], '"3"')
          assert.deepEqual(JSON.parse(data), { argv: ["/bin/cat", "/tmp/worker-sdk-smoke"] })
          return json({ exec_id: "exec" })
        case "GET /v1/execs/exec":
        case "GET /v1/execs/exec/output":
          return json(output)
        case "POST /v1/machines/vm/stop":
          assert.equal(req.headers["if-match"], '"4"')
          assert.deepEqual(JSON.parse(data), { expected_generation: 2 })
          if (mode === "both") {
            res.statusCode = 409
            return json({ error: { code: "CAPABILITY_UNSUPPORTED", message: "The fixture rejected stop",
              request_id: "stop", capability: "lifecycle.stop", reason_code: "STOP_BARRIER_UNAVAILABLE" } })
          }
          return json({ operation_id: "stop" })
        case "DELETE /v1/machines/vm":
          assert.equal(machine.power_state, "stopped")
          assert.equal(req.headers["if-match"], '"5"')
          assert.deepEqual(JSON.parse(data), { expected_generation: 2 })
          return json({ operation_id: "delete" })
        default: assert.fail(route)
      }
    } catch (err) {
      res.writeHead(400, { "Content-Type": "application/json" }).end(JSON.stringify({
        error: { code: "FIXTURE_ERROR", message: err.message },
      }))
    }
  })
  server.listen(0, "127.0.0.1")
  t.after(() => new Promise(resolve => server.close(resolve)))
  await once(server, "listening")
  const env = {
    SANDBOX_URL: "http://127.0.0.1:" + server.address().port, SANDBOX_TOKEN: "platform-token",
    SANDBOX_TEMPLATE_ID: "t_system", SDK_SMOKE_KEY: "worker-key",
  }
  const url = workerd ? await workerAddress(t, env) : "http://worker.example.test/"
  const call = headers => {
    const request = new Request(url, { method: "POST", headers })
    return workerd ? fetch(request) : worker.fetch(request, env)
  }
  assert.equal((await call()).status, 401)
  const response = await call({ Authorization: "Bearer worker-key" })
  if (mode === "both") {
    assert.equal(response.status, 502)
    assert.deepEqual(await response.json(), { machineId: "vm",
      businessError: { stage: "upload", status: 409, code: "FILES_UNAVAILABLE", message: "The fixture rejected file access", requestId: "write" },
      cleanup: { state: "failed", stage: "stop", status: 409, code: "CAPABILITY_UNSUPPORTED",
        message: "The fixture rejected stop", requestId: "stop", capability: "lifecycle.stop",
        reasonCode: "STOP_BARRIER_UNAVAILABLE", powerState: "running", bindingGeneration: 2, runtimeInstanceId: "system-fixture",
        stopCapability: stopSupported },
    })
    assert.deepEqual(routes.slice(-4), [
      "PUT /v1/machines/vm/files/v2/write", "GET /v1/machines/vm", "GET /v1/machines/vm/wait", "POST /v1/machines/vm/stop",
    ])
    assert.equal(routes.includes("DELETE /v1/machines/vm"), false)
    return
  }
  if (mode === "unsupported") {
    assert.equal(response.status, 502)
    const error = await response.json()
    assert.equal(error.result.stdout, marker.toString())
    assert.equal(error.cleanup.stage, "wait_stop")
    assert.deepEqual(error.cleanup.stopCapability, stopUnsupported)
    assert.equal(routes.filter(route => route === "GET /v1/machines/vm/wait").length, 1)
    assert.equal(routes.includes("POST /v1/machines/vm/stop"), false)
    assert.equal(routes.includes("DELETE /v1/machines/vm"), false)
    return
  }
  assert.equal(response.status, 200, await response.clone().text())
  assert.deepEqual(await response.json(), { machineId: "vm", bytes: marker.length, exitCode: 0, stdout: marker.toString(), deleted: true })
  assert.deepEqual(routes, [
    "GET /v1/runtime-profiles", "GET /v1/runtime-profiles", ...(remote ? ["GET /v1/runtime-profiles"] : []),
    "POST /v1/machines", "GET /v1/operations/create/wait", "GET /v1/machines/vm", "GET /v1/machines/vm/wait",
    "PUT /v1/machines/vm/files/v2/write", "GET /v1/machines/vm/files/v2/read", "POST /v1/machines/vm/execs",
    "GET /v1/execs/exec", "GET /v1/execs/exec/output",
    "GET /v1/machines/vm", "GET /v1/machines/vm/wait", "POST /v1/machines/vm/stop", "GET /v1/operations/stop/wait",
    "GET /v1/machines/vm", "DELETE /v1/machines/vm", "GET /v1/operations/delete/wait", "GET /v1/machines/vm",
  ])
}

for (const remote of [false, true]) {
  const runtime = remote ? "remote placement" : "local runtime"
  test(`Workers example runs create, query, file, Exec and cleanup using ${runtime} in ${workerd ? "workerd" : "Node fetch"}`,
    t => checkWorker(t, remote))
}

test("Workers example preserves both a workflow failure and its cleanup failure", t => checkWorker(t, false, "both"))
test("Workers example reports permanent stop refusal without waiting", t => checkWorker(t, false, "unsupported"))

if (process.env.SDK_TEST_WORKERD_LIVE === "1") {
  test("workerd uses the browser SDK against the isolated platform", { timeout: 8 * 60_000 }, async t => {
    assert.ok(workerd, "Set SDK_TEST_WORKERD to the workerd binary")
    const vars = Object.fromEntries(["SANDBOX_URL", "SANDBOX_TOKEN", "SANDBOX_TEMPLATE_ID", "SDK_SMOKE_KEY"]
      .map(name => {
        assert.ok(process.env[name], `Set ${name}`)
        return [name, process.env[name]]
      }))
    const address = await workerAddress(t, vars, {
      allow: process.env.SDK_TEST_WORKERD_PLATFORM_CIDR ?? "public",
      ca: process.env.SDK_TEST_WORKERD_PLATFORM_CA,
    })
    const response = await fetch(address, { method: "POST", headers: { Authorization: `Bearer ${vars.SDK_SMOKE_KEY}` } })
    assert.equal(response.status, 200, await response.clone().text())
    const { machineId, ...result } = await response.json()
    assert.ok(machineId)
    assert.deepEqual(result, { bytes: 16, exitCode: 0, stdout: "worker-sdk-smoke", deleted: true })
    t.diagnostic(`Created, exercised and deleted ${machineId}`)
  })
}
