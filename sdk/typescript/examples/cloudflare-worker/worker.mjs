import { BrowserClient } from "@sandbox-platform/client/browser"

function failure(stage, error) {
  return {
    stage, message: error.message ?? String(error), status: error.status, code: error.code,
    reasonCode: error.detail?.reason_code, capability: error.detail?.capability,
    operationId: error.operationId, requestId: error.requestId,
  }
}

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
    let stage = "placement"
    let businessError
    let result
    let cleanup = { state: "not_started" }
    try {
      const placement = await client.machines.systemPlacement()
      stage = "create"
      const create = await client.machines.create({
        ...placement,
        name: `sdk-worker-${crypto.randomUUID().slice(0, 8)}`,
        template_id: env.SANDBOX_TEMPLATE_ID,
        start: true,
      })
      machineId = create.machine_id
      stage = "wait_create"
      const created = await client.operations.waitSuccess(create.operation_id, wait)
      machineId = created.machine_id ?? machineId
      stage = "get_machine"
      const machine = await client.machines.get(machineId)
      if (machine.machine_id !== machineId) throw new Error("Unexpected machine identity")

      stage = "wait_exec"
      const ready = await client.machines.waitExecReady(machineId, wait)
      const blob = new Blob([marker])
      const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", await blob.arrayBuffer()))
      const sha256 = Array.from(digest, byte => byte.toString(16).padStart(2, "0")).join("")
      stage = "upload"
      const file = await client.fs.write(machineId, path, blob, { sha256 })
      if (file.state !== "completed" || file.bytes !== blob.size || file.sha256 !== sha256) {
        throw new Error("File upload receipt did not match the request")
      }
      stage = "read_file"
      const read = await client.fs.read(machineId, path)
      if (await read.text() !== marker) throw new Error("File content mismatch")

      stage = "start_exec"
      const exec = await client.execs.start(machineId, { argv: ["/bin/cat", path] }, { revision: ready.revision })
      stage = "read_exec"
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
      result = { machineId, bytes: blob.size, exitCode: exit.exit_code, stdout }
    } catch (error) {
      businessError = failure(stage, error)
    } finally {
      let current
      try {
        if (machineId) {
          stage = "inspect"
          current = await client.machines.get(machineId)
          if (current.power_state !== "stopped") {
            stage = "wait_stop"
            const capability = current.capabilities?.["lifecycle.stop"]
            if (capability?.status === "unsupported" && capability.reason_code !== "STOP_BARRIER_UNAVAILABLE") {
              throw new Error("The runtime does not support safe System stop")
            }
            const ready = await client.machines.waitCapability(machineId, "lifecycle.stop", wait)
            if (ready.binding_generation !== current.binding_generation ||
                ready.binding?.execution_epoch !== current.binding?.execution_epoch) {
              throw new Error("The machine execution changed while waiting for safe stop")
            }
            current = ready
            stage = "stop"
            const stop = await client.machines.power(machineId, "stop", {
              revision: current.revision, generation: current.binding_generation,
            })
            await client.operations.waitSuccess(stop.operation_id, wait)
            stage = "verify_stopped"
            const stopped = await client.machines.get(machineId)
            if (stopped.power_state !== "stopped" || stopped.binding_generation !== current.binding_generation) {
              throw new Error("The original machine binding did not reach stopped")
            }
            current = stopped
          }
          stage = "delete"
          const deletion = await client.machines.delete(machineId, {
            revision: current.revision, generation: current.binding_generation,
          })
          await client.operations.waitSuccess(deletion.operation_id, wait)
          stage = "verify_deleted"
          const deleted = await client.machines.get(machineId)
          if (deleted.desired_power !== "deleted" || !deleted.deleted_at) throw new Error("Machine was not marked deleted")
          cleanup = { state: "deleted" }
        }
      } catch (error) {
        cleanup = { state: "failed", ...failure(stage, error),
          powerState: current?.power_state, bindingGeneration: current?.binding_generation,
          runtimeInstanceId: current?.binding?.runtime_instance_id,
          stopCapability: current?.capabilities?.["lifecycle.stop"],
        }
      } finally {
        client.close()
      }
    }
    if (businessError || cleanup.state !== "deleted") {
      return Response.json({ machineId, result, businessError, cleanup }, { status: 502 })
    }
    return Response.json({ ...result, deleted: true })
  },
}
