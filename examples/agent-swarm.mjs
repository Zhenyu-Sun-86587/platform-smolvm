// Use an existing native-Fork source with a configured harness.
import { randomUUID } from "node:crypto"
import { mkdir, writeFile } from "node:fs/promises"
import { join } from "node:path"
import { parseArgs } from "node:util"
import { NodeClient, OperationError, UnknownWriteError } from "../sdk/typescript/dist/node.js"

const assignments = [
  "Review the workspace README for missing setup steps.",
  "Review the workspace's validation commands and identify a fast smoke test.",
  "Review the workspace layout and describe where a small feature should be implemented.",
]
const { values, positionals } = parseArgs({
  allowPositionals: true,
  options: {
    parallel: { type: "string", default: "2" },
    harness: { type: "string", default: "codex" },
    model: { type: "string" },
    "guest-account": { type: "boolean" },
    "keep-workers": { type: "boolean" },
    output: { type: "string", default: "swarm-results" },
    help: { type: "boolean" },
  },
})
if (values.help) {
  console.log("node examples/agent-swarm.mjs SOURCE [--parallel 1–3] [--harness NAME] [--model MODEL] [--guest-account] [--keep-workers] [--output DIR]")
  process.exit(0)
}
const [source] = positionals
const parallel = Number(values.parallel)
const { SANDBOX_URL: url, SANDBOX_TOKEN: token } = process.env
if (!url || !token || !source || positionals.length !== 1 || ![1, 2, 3].includes(parallel)) {
  throw new Error("Set SANDBOX_URL/SANDBOX_TOKEN and provide a source machine ID and parallelism between 1 and 3")
}
const runId = "swarm-" + randomUUID().replaceAll("-", "")
const names = assignments.map((_, index) => runId + "-" + index)
const output = join(values.output, runId)
const start = { harness: values.harness, model: values.model, guest_account: values["guest-account"] }
const client = new NodeClient(url, token)
const log = item => console.log(JSON.stringify(item))

async function recoverFork(error) {
  if (error.operationId) return client.operations.get(error.operationId)
  for await (const op of client.operations.list()) {
    if (op.kind !== "fork_batch" || op.machine_id !== source || op.children?.length !== names.length) continue
    const ordered = [...op.children].sort((a, b) => a.ordinal - b.ordinal)
    const machines = await Promise.all(ordered.map(child => client.machines.get(child.machine_id)))
    if (machines.every((machine, index) => machine.name === names[index])) return op
  }
  throw error
}

async function acceptedOperation(action) {
  try {
    return await action()
  } catch (error) {
    if (!(error instanceof UnknownWriteError) || !error.operationId) throw error
    return client.operations.get(error.operationId)
  }
}

async function worker(child) {
  const id = child.machine_id
  const assignment = assignments[child.ordinal]
  const guestFile = "/workspace/" + runId + ".txt"
  const accepted = await acceptedOperation(() => client.tasks.start(id, {
    argv: ["/bin/sh", "-c", 'printf "%s\\n" "$1" > "$2"', "agent-swarm", assignment, guestFile],
    cwd: "/workspace",
  }))
  log({ machine_id: id, task_operation_id: accepted.operation_id })
  const op = await client.operations.waitSuccess(accepted.operation_id)
  const taskId = op.result.task_id
  const task = await client.tasks.wait(taskId)
  if (task.state !== "succeeded" || task.exit_code !== 0) throw new Error("Task did not succeed: " + taskId)
  const file = join(output, child.ordinal + ".txt")
  const data = await client.files.read(id, guestFile, { length: 16384 })
  await writeFile(file, data.bytes)
  log({ machine_id: id, task_id: taskId, output_file: file })
  const result = await client.agents.run(id, {
    request_id: runId + "-work-" + child.ordinal,
    input: assignment + " Read the relevant files and give a concise report. Do not modify the repository.",
  }, { start: { ...start, request_id: runId + "-start-" + child.ordinal } })
  log({ machine_id: id, operation_id: result.operation_id, session_id: result.session_id,
    request_id: result.request_id, finish_reason: result.turn.finish_reason })
  if (result.turn.finish_reason !== "done") throw new Error("Agent Session did not complete: " + result.session_id)
  await writeFile(join(output, child.ordinal + "-agent.txt"), result.reply)
  return result.reply
}

async function run() {
  await mkdir(output, { recursive: true })
  let fork
  try {
    fork = await client.machines.forkBatch(source, { children: names.map(name => ({ name })), require_independent: true })
  } catch (error) {
    if (!(error instanceof UnknownWriteError)) throw error
    fork = await recoverFork(error)
  }
  const operationId = fork.operation_id
  log({ source_machine_id: source, fork_operation_id: operationId, output_dir: output })
  try {
    fork = await client.operations.waitSuccess(operationId)
  } catch (error) {
    if (!(error instanceof OperationError) || error.operation.effect !== "partial") throw error
    fork = error.operation
  }
  const children = fork.children?.filter(child => child.state === "ready") ?? []
  if (!children.length) throw new Error("Fork has no ready children: " + operationId)
  log({ fork_operation_id: operationId, children })
  const reports = []
  const failures = []
  for (let first = 0; first < children.length; first += parallel) {
    const batch = await Promise.allSettled(children.slice(first, first + parallel).map(worker))
    for (const result of batch) {
      if (result.status === "fulfilled") reports.push(result.value)
      else failures.push(String(result.reason))
    }
  }
  if (children.length !== assignments.length) failures.push("Some Fork targets did not become ready")
  if (reports.length) {
    const lead = await client.agents.run(source, {
      request_id: runId + "-lead-work",
      input: "Summarize these independent workspace reports and list the top follow-ups.\n\n" + reports.join("\n\n"),
    }, { start: { ...start, request_id: runId + "-lead-start" } })
    log({ machine_id: source, operation_id: lead.operation_id, session_id: lead.session_id, finish_reason: lead.turn.finish_reason })
    if (lead.turn.finish_reason === "done") await writeFile(join(output, "lead.txt"), lead.reply)
    else failures.push("Lead Agent Session did not finish")
  }
  if (failures.length || values["keep-workers"]) {
    log({ retained_machine_ids: children.map(child => child.machine_id), errors: failures })
    if (failures.length) throw new Error(`Swarm had ${failures.length} failures. See ${output}.`)
  } else {
    for (const child of children) {
      const id = child.machine_id
      const stopped = await acceptedOperation(() => client.machines.power(id, "stop"))
      log({ machine_id: id, stop_operation_id: stopped.operation_id })
      await client.operations.waitSuccess(stopped.operation_id)
      const deleted = await acceptedOperation(() => client.machines.delete(id))
      log({ machine_id: id, delete_operation_id: deleted.operation_id })
      await client.operations.waitSuccess(deleted.operation_id)
    }
  }
}

try {
  await run()
} finally {
  client.close()
}
