import { BrowserClient } from "@sandbox-platform/client/browser"

export default {
  async fetch(request, env) {
    if (request.method !== "POST" || new URL(request.url).pathname !== "/") {
      return new Response(null, { status: 404 })
    }
    if (!env.SDK_SMOKE_KEY || request.headers.get("Authorization") !== `Bearer ${env.SDK_SMOKE_KEY}`) {
      return new Response(null, { status: 401 })
    }
    const client = new BrowserClient(env.SANDBOX_URL, env.SANDBOX_TOKEN)
    const wait = { timeoutMs: 120_000 }
    const marker = "worker-sdk-smoke"
    const path = "/tmp/worker-sdk-smoke"
    let machineId
    try {
      const create = await client.machines.create({
        name: `sdk-worker-${crypto.randomUUID().slice(0, 8)}`,
        template_id: env.SANDBOX_TEMPLATE_ID,
        start: true,
      })
      machineId = create.machine_id
      const created = await client.operations.waitSuccess(create.operation_id, wait)
      machineId = created.machine_id ?? machineId
      const machine = await client.machines.get(machineId)
      if (machine.machine_id !== machineId) throw new Error("Unexpected machine identity")

      const ready = await client.machines.waitExecReady(machineId, wait)
      const blob = new Blob([marker])
      const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", await blob.arrayBuffer()))
      const sha256 = Array.from(digest, byte => byte.toString(16).padStart(2, "0")).join("")
      const file = await client.fs.write(machineId, path, blob, { sha256 })
      if (file.state !== "completed") throw new Error("File upload did not complete")
      const read = await client.fs.read(machineId, path)
      if (await read.text() !== marker) throw new Error("File content mismatch")

      const exec = await client.execs.start(machineId, { argv: ["/bin/cat", path] }, { revision: ready.revision })
      const exit = await client.execs.wait(exec.exec_id, wait)
      let stdout = ""
      const decoder = new TextDecoder()
      for await (const page of client.execs.output(exec.exec_id)) {
        for (const frame of page.output) {
          if (frame.stream === "stdout") stdout += decoder.decode(frame.bytes, { stream: true })
        }
      }
      stdout += decoder.decode()
      if (exit.exit_code !== 0 || stdout !== marker) throw new Error("Unexpected Exec result")
      return Response.json({ machineId, bytes: blob.size, exitCode: exit.exit_code, stdout, deleted: true })
    } finally {
      try {
        if (machineId) {
          const deletion = await client.machines.delete(machineId)
          await client.operations.waitSuccess(deletion.operation_id, wait)
        }
      } finally {
        client.close()
      }
    }
  },
}
