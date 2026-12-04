import { randomUUID } from "node:crypto"
import { mkdirSync, renameSync, rmSync, writeFileSync } from "node:fs"
import { registerHooks } from "node:module"
import { dirname, join } from "node:path"
import { setTimeout as wait } from "node:timers/promises"
import { fileURLToPath, pathToFileURL } from "node:url"
import ts from "typescript"
import { GuestClient } from "@sandbox-platform/client/node"
import { vsockFetch } from "./node_modules/@sandbox-platform/client/dist/vsock.js"
import { openObjects } from "./objects.mjs"
import { machineToolkitPrefix, preflight, resolveLocal } from "./preflight.mjs"
import { parseSchedule } from "./schedule.mjs"

const runtimeKey = Symbol.for("@sandbox-platform/automation.runtime")

function installLoader(toolModules) {
  const installedPackages = new Set(["@sandbox-platform/automation", "@sandbox-platform/client"])
  return registerHooks({
    resolve(specifier, context, nextResolve) {
      if (specifier.startsWith(machineToolkitPrefix)) {
        const toolkit = specifier.slice(machineToolkitPrefix.length)
        const module = toolModules.get(toolkit)
        if (!module) throw new Error(`Import the app ${toolkit} with a literal module path in a managed automation`)
        return nextResolve(module, context)
      }
      const base = specifier.split("/").slice(0, 2).join("/")
      if (installedPackages.has(base)) return nextResolve(specifier, { ...context, parentURL: import.meta.url })
      try {
        return nextResolve(specifier, context)
      } catch (error) {
        if (context.parentURL?.startsWith("file:") &&
            ["ERR_MODULE_NOT_FOUND", "ERR_UNSUPPORTED_DIR_IMPORT"].includes(error.code) &&
            (/^\.\.?\//.test(specifier) || specifier.startsWith("file:"))) {
          const local = resolveLocal(fileURLToPath(new URL(specifier, context.parentURL)))
          if (local) return nextResolve(pathToFileURL(local).href, context)
        }
        throw error
      }
    },
    load(url, context, nextLoad) {
      if (!url.startsWith("file:") || !/\.[cm]?tsx?$/.test(new URL(url).pathname) || url.includes("/node_modules/")) {
        return nextLoad(url, context)
      }
      const filename = fileURLToPath(url)
      const current = nextLoad(url, { ...context, format: "module" })
      const commonJS = filename.endsWith(".cts")
      const result = ts.transpileModule(Buffer.from(current.source).toString(), { fileName: filename, compilerOptions: {
        module: commonJS ? ts.ModuleKind.CommonJS : ts.ModuleKind.ESNext,
        target: ts.ScriptTarget.ESNext, jsx: ts.JsxEmit.ReactJSX, inlineSourceMap: true, inlineSources: true,
        isolatedModules: true,
      } })
      return { format: commonJS ? "commonjs" : "module", source: result.outputText, shortCircuit: true }
    },
  })
}

function guestAPI(config) {
  const wire = vsockFetch(6001, 10000, "python3")
  return async (method, body) => {
    const url = new URL(`/v1/guest/automation/${config.run_id}/${method}`, "http://guest-relay")
    const request = {
      method: "POST",
      headers: { "content-type": "application/json", authorization: `Bearer ${config.proof}` },
      body: JSON.stringify(body ?? {}),
    }
    for (let attempt = 0; ; attempt++) {
      const response = await wire(url, { ...request, signal: AbortSignal.timeout(["tool", "machine-tool"].includes(method) ? 120000 : 20000) })
      const value = await response.json().catch(error => {
        if (response.ok) throw error
        return {}
      })
      if (response.ok) return value
      const detail = value.error ?? value
      // The relay can reject the handshake before dispatch while Worker proof
      // is unavailable. Legacy relays return 401 for this condition.
      const proofUnavailable =
        (response.status === 503 && detail.code === "RUNTIME_UNAVAILABLE") ||
        (response.status === 401 && detail.code === "UNAUTHENTICATED")
      if (method === "preflight" && proofUnavailable && attempt < 4) {
        await wait(250 * 2 ** attempt)
        continue
      }
      throw Object.assign(new Error(detail.message || `Automation ${method} failed (${response.status})`), detail, { status: response.status })
    }
  }
}

function guestActivity(config) {
  if (!config) return () => {}
  const dir = "/run/sandbox-automation"
  mkdirSync(dir, { recursive: true, mode: 0o700 })
  const path = join(dir, config.run_id + ".json")
  process.once("exit", () => rmSync(path, { force: true }))
  let previous
  return busy => {
    if (busy === previous) return
    const partial = path + ".tmp"
    writeFileSync(partial, JSON.stringify({ pid: process.pid, busy }), { mode: 0o600 })
    renameSync(partial, path)
    previous = busy
  }
}

async function main() {
  const [, , mode, marker, entry, ...args] = process.argv
  if (!["preflight", "run"].includes(mode) || marker !== "--" || !entry) {
    console.error("Usage: sandbox-automation preflight|run -- /absolute/path.run.ts [arguments...]")
    process.exitCode = 2
    return
  }
  const { machine_toolkits: machineToolkits, ...plan } = preflight(entry)
  if (mode === "preflight") {
    console.log(JSON.stringify({ ...plan, machine_toolkits: machineToolkits }))
    return
  }

  const config = process.env.SANDBOX_AUTOMATION_EXECUTION ? JSON.parse(process.env.SANDBOX_AUTOMATION_EXECUTION) : undefined
  delete process.env.SANDBOX_AUTOMATION_EXECUTION
  if (config?.bridge_proof) process.env.SANDBOX_GUEST_BRIDGE_SOURCE_PROOF = `automation.${config.run_id}.${config.bridge_proof}`
  const api = config ? guestAPI(config) : undefined
  const sdk = new GuestClient()
  if (config) {
    // The host verifies the private launch against its attested Guest peer.
    // The SDK still discovers its ordinary grant when the script uses it.
    const decision = await api("preflight", { ...plan, authorize_schedule: true })
    if (decision.blocked) {
      for (const dependency of decision.bindings) {
        if (dependency.connection_id) continue
        const alias = dependency.alias || "default"
        console.error(`Connect ${dependency.toolkit} (${alias})${dependency.authorization_url ? ": " + dependency.authorization_url : ""}`)
      }
      return
    }
  } else if (plan.bindings.length || machineToolkits.length) {
    throw new Error("Toolkit use requires a managed Automation launch")
  }

  const toolModules = new Map()
  for (const toolkit of machineToolkits) {
    const { source } = await api("machine-toolkit", { toolkit })
    const code = ts.transpileModule(source, { compilerOptions: {
      module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ESNext, isolatedModules: true,
    } }).outputText
    toolModules.set(toolkit, "data:text/javascript;base64," + Buffer.from(code).toString("base64"))
  }

  let objects
  const publishActivity = guestActivity(config)
  let pending = 1, settled = false, triggerLoop = false
  const handlers = new Map()
  const scheduleUpdates = new Map()
  const add = (registration, handler, schedule) => {
    if (settled) throw new Error("Register handlers before the top level settles")
    if (typeof handler !== "function") throw new TypeError("A callback is required")
    const id = "reg_" + String(handlers.size + 1)
    handlers.set(id, { ...registration, id, handler, schedule })
  }
  const runHandler = async (registration, payload) => {
    pending++
    publishActivity(true)
    try {
      await registration.handler(payload)
      return ""
    } catch (error) {
      console.error(`Automation handler ${registration.id} failed:`, error)
      return "handler_failed"
    } finally {
      publishActivity(--pending > 0)
    }
  }
  const runtime = Object.freeze({
    sdk,
    device: api ? Object.freeze({
      share: async (name, { device, head, tail, range } = {}) => new Uint8Array(Buffer.from(
        (await api("device", { type: "file_read", share: name, device, head, tail, range })).data, "base64")),
      clipboard: async ({ device } = {}) => new Uint8Array(Buffer.from(
        (await api("device", { type: "clipboard_png", device })).data, "base64")),
    }) : undefined,
    object: name => (objects ??= openObjects()).object(name),
    panic(message) {
      console.error(message || "Automation panic")
      process.exit(1)
    },
    every(value, callback) {
      const schedule = parseSchedule(value)
      add({ kind: "schedule", spec: schedule.spec }, callback, schedule)
    },
    on(trigger, callback) { add({ kind: "trigger", ...trigger }, callback) },
    async tool({ machine_scoped, ...tool }) {
      if (!api) throw new Error("Toolkit use requires a managed Automation launch")
      const result = await api(machine_scoped ? "machine-tool" : "tool", { ...tool, invocation_id: "inv_" + randomUUID() })
      if (result.state === "completed" && !result.code) return result.data
      throw Object.assign(new Error(result.code || "Tool execution failed"), result)
    },
  })
  Object.defineProperty(globalThis, runtimeKey, { value: runtime })
  publishActivity(true)
  installLoader(toolModules)
  process.chdir(dirname(entry))
  process.argv = [process.argv[0], entry, ...args]
  await import(pathToFileURL(entry).href)
  settled = true

  const manifest = []
  for (const { handler, schedule, ...registration } of handlers.values()) {
    if (schedule) registration.next_at = new Date(schedule.after(Date.now())).toISOString()
    if (registration.kind === "trigger") triggerLoop = true
    manifest.push(registration)
  }
  if (api) await api("settle", { registrations: manifest, source: handlers.size ? plan.source : undefined })
  publishActivity(--pending > 0)
  if (!handlers.size) return

  let reportTimer
  function report(reg, when) {
    if (!api) return
    scheduleUpdates.set(reg.id, new Date(when).toISOString())
    if (reportTimer) return
    reportTimer = setTimeout(async () => {
      reportTimer = undefined
      const updates = Object.fromEntries(scheduleUpdates)
      scheduleUpdates.clear()
      try { await api("schedule", { next_at: updates }) }
      catch {
        for (const [id, at] of Object.entries(updates)) if (!scheduleUpdates.has(id)) scheduleUpdates.set(id, at)
      }
    }, 1000)
    reportTimer.unref()
  }

  const scheduleTimers = new Map()
  const authorizationEnded = (error) => ["NOT_FOUND", "GENERATION_MISMATCH", "UNAUTHENTICATED", "PERMISSION_DENIED"].includes(error.code)
  const stopSchedules = () => {
    for (const timer of scheduleTimers.values()) clearTimeout(timer)
    scheduleTimers.clear()
  }

  function arm(registration, due) {
    const timer = setTimeout(() => {
      scheduleTimers.delete(registration.id)
      const now = Date.now()
      if (now < due) {
        arm(registration, due)
        return
      }
      const next = registration.schedule.after(now)
      arm(registration, next)
      const payload = { scheduled_at: new Date(due).toISOString() }
      if (config?.authorize_schedule) {
        void api("schedule", { next_at: { [registration.id]: new Date(next).toISOString() } })
          .then(() => runHandler(registration, payload))
          .catch((error) => {
            if (authorizationEnded(error)) stopSchedules()
            console.error(`Automation schedule was not authorized: ${error.message}`)
          })
      } else {
        report(registration, next)
        void runHandler(registration, payload)
      }
    }, Math.min(Math.max(due - Date.now(), 0), 2147483647))
    if (config?.authorize_schedule) scheduleTimers.set(registration.id, timer)
  }

  for (const registration of manifest) if (registration.kind === "schedule") {
    arm(handlers.get(registration.id), Date.parse(registration.next_at))
  }
  if (!triggerLoop) return
  if (!api) throw new Error("Triggers require a managed Automation launch")
  const acknowledge = new Map()
  let activeEvents = 0
  for (;;) {
    try {
      for (const [id, reason] of acknowledge) {
        try {
          await api("ack", { id, reason })
          acknowledge.delete(id)
        } catch (error) {
          if (["NOT_FOUND", "GENERATION_MISMATCH", "UNAUTHENTICATED", "PERMISSION_DENIED"].includes(error.code)) {
            acknowledge.delete(id)
          }
        }
      }
      if (activeEvents < 16) {
        const batch = await api("pending", { limit: 16 - activeEvents })
        for (const delivery of batch.items ?? []) {
          if (Date.parse(delivery.expires_at) <= Date.now()) {
            acknowledge.set(delivery.id, "delivery_expired")
            continue
          }
          activeEvents++
          void (async () => {
            const results = await Promise.all(delivery.registration_ids.map(id => {
              const handler = handlers.get(id)
              if (!handler) return "registration_missing"
              return runHandler(handler, delivery.payload)
            }))
            acknowledge.set(delivery.id, results.find(Boolean) ?? "")
          })().finally(() => activeEvents--)
        }
      }
    } catch (error) {
      if (config?.authorize_schedule && authorizationEnded(error)) {
        stopSchedules()
        return
      }
      // A paused or replaced execution cannot claim new events. Polling is
      // reconciled against the attested generation by the platform.
    }
    await wait(2000)
  }
}

try {
  await main()
} catch (error) {
  console.error(error instanceof Error ? error.stack : error)
  process.exitCode = 1
}
