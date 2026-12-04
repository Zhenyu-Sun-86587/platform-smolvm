import assert from "node:assert/strict"
import { createHash } from "node:crypto"
import { createServer } from "node:http"
import { once } from "node:events"
import { test } from "node:test"
import worker from "../examples/cloudflare-worker/worker.mjs"

test("Workers example uses fetch through build, query, file, Exec and cleanup", async t => {
  const marker = Buffer.from("worker-sdk-smoke")
  const output = { exec_id: "exec", done: true, exit_code: 0, next: marker.length, end: marker.length,
    output: [{ stream: "stdout", data: marker.toString("base64") }] }
  const machine = { machine_id: "vm", revision: 3, binding_generation: 2, power_state: "running" }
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
        case "POST /v1/machines": {
          const body = JSON.parse(data)
          assert.match(body.name, /^sdk-worker-/)
          assert.equal(body.template_id, "t_system")
          assert.equal(body.start, true)
          return json({ machine_id: "vm", operation_id: "create" })
        }
        case "GET /v1/operations/create/wait":
        case "GET /v1/operations/delete/wait":
          return json({ machine_id: "vm", state: "succeeded" })
        case "GET /v1/operations/stop/wait":
          machine.power_state = "stopped"
          machine.revision++
          return json({ machine_id: "vm", state: "succeeded" })
        case "GET /v1/machines/vm": return json(machine)
        case "GET /v1/machines/vm/wait":
          assert.equal(url.searchParams.get("until"), "exec")
          return json(machine)
        case "PUT /v1/machines/vm/files/v2/write":
          assert.equal(url.searchParams.get("path"), "/tmp/worker-sdk-smoke")
          assert.equal(req.headers["x-content-sha256"], createHash("sha256").update(marker).digest("hex"))
          assert.equal(req.headers["x-file-size"], String(marker.length))
          assert.deepEqual(data, marker)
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
          assert.equal(req.headers["if-match"], '"3"')
          assert.deepEqual(JSON.parse(data), { expected_generation: 2 })
          return json({ operation_id: "stop" })
        case "DELETE /v1/machines/vm":
          assert.equal(machine.power_state, "stopped")
          assert.equal(req.headers["if-match"], '"4"')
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
  const url = "http://worker.example.test/"
  assert.equal((await worker.fetch(new Request(url, { method: "POST" }), env)).status, 401)
  const response = await worker.fetch(new Request(url, {
    method: "POST", headers: { Authorization: "Bearer worker-key" },
  }), env)
  assert.deepEqual(await response.json(), { machineId: "vm", bytes: marker.length, exitCode: 0, stdout: marker.toString(), deleted: true })
  assert.deepEqual(routes, [
    "POST /v1/machines", "GET /v1/operations/create/wait", "GET /v1/machines/vm", "GET /v1/machines/vm/wait",
    "PUT /v1/machines/vm/files/v2/write", "GET /v1/machines/vm/files/v2/read", "POST /v1/machines/vm/execs",
    "GET /v1/execs/exec", "GET /v1/execs/exec/output",
    "GET /v1/machines/vm", "POST /v1/machines/vm/stop", "GET /v1/operations/stop/wait",
    "GET /v1/machines/vm", "DELETE /v1/machines/vm", "GET /v1/operations/delete/wait",
  ])
})
