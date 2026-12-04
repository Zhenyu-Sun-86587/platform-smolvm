import assert from "node:assert/strict"
import { GuestClient, PlatformError } from "./ts/dist/node.js"

const client = new GuestClient({ python: "/opt/sandbox-automation/python/bin/python3" })
const timeoutMs = 25_000
const source = (await client.identity()).machine_id
try {
  await assert.rejects(client.agents.list(source).next(), (error) => error instanceof PlatformError && error.status === 403)
  const created = await client.create("m05-parallel-typescript")
  const child = (await client.waitOperationSuccess(created.operation_id, { timeoutMs })).machine_id
  const sessions = []
  const running = []
  const controller = new AbortController()
  let deleted, turns, readyMachine
  try {
    readyMachine = await client.get(`machines/${child}/wait?until=capability&capability=persistent_task`)
    assert.equal(readyMachine.task_metadata_status, "complete")
    console.error(JSON.stringify({ child, task_ready: readyMachine.binding.execution_epoch }))
    const labels = ["ts-alpha", "ts-beta"]
    for (const label of labels) {
      sessions.push(await client.agents.start(child, { harness: "antigravity", cwd: "/root", request_id: `start-${label}` }, { timeoutMs }))
    }
    const progress = new Map()
    const { promise: ready, resolve } = Promise.withResolvers()
    let completed = 0
    for (const [i, label] of labels.entries()) {
      running.push(client.agents.run(child, { input: `fixture hold ${label}`, request_id: `msg-${label}` }, {
        sessionId: sessions[i].session_id, timeoutMs, signal: controller.signal,
        onEvent(event) {
          if (event.type === "message.delta" && event.payload?.delta?.includes(`progress ${label}`)) {
            progress.set(label, event.seq)
            if (progress.size === labels.length) resolve()
          }
        },
      }).then((result) => { completed++; return result }))
    }
    const results = Promise.all(running)
    try {
      await Promise.race([ready, results])
      assert.equal(progress.size, 2)
      assert.equal(completed, 0, "both provider turns must be active at once")
      const released = await client.guestExec(child, {
        command: ["/usr/bin/touch", ...labels.map((label) => `/tmp/m05-agent-fixture/${label}.release`)],
      })
      assert.equal(released.exit_code, 0)
      turns = (await results).map((run, i) => {
        const label = labels[i]
        assert.equal(run.reason, "done")
        assert.equal(run.reply, `progress ${label}\nanswer ${label}`)
        return { session: sessions[i].session_id, operation: sessions[i].operation_id,
                 request: run.request_id, turn: run.turn.turn_id, progress_seq: progress.get(label) }
      })
    } finally {
      controller.abort()
      await Promise.allSettled(running)
    }
  } finally {
    for (const session of sessions) await client.agents.close(session.session_id)
    await client.get(`machines/${child}/wait?until=capability&capability=lifecycle.stop`)
    const stopped = await client.changePower(child, "stop")
    await client.waitOperationSuccess(stopped.operation_id, { timeoutMs })
    deleted = await client.deleteMachine(child)
    await client.waitOperationSuccess(deleted.operation_id, { timeoutMs })
  }
  console.log(JSON.stringify({ source, child, created: created.operation_id, deleted: deleted.operation_id,
    binding_generation: readyMachine.binding_generation, execution_epoch: readyMachine.binding.execution_epoch,
    denied: 403, turns }))
} finally {
  await client.close()
}
