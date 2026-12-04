import type {
  Client, CreateMachine, ForkBatch, GuestFileEntry, GuestFileUpload, Machine, MachineWriteOptions,
  Operation, Page, ResourcePatch, Task, TaskSpec, WriteOptions,
} from "./index.js"
import { machine, task } from "./index.js"
import { guestTargetHeader } from "./transport.js"
import { PlatformError } from "./errors.js"
import { checkedInteger, decodeBytes, observeUntil, query } from "./streaming.js"
import type { WaitOptions } from "./streaming.js"
import { MachineSpecsResource, machineLabelQuery } from "./machine-spec.js"
import { suggestMachineName } from "./machine-name.js"
import type { SpecDeleteAfter, SpecExpectation } from "./machine-spec.js"
import { guestSelfDeleteHeaders } from "./guest-self-delete.js"
import type { GuestSelfDeleteIntent } from "./guest-self-delete.js"

export interface PageOptions { cursor?: string; limit?: number; signal?: AbortSignal }
export interface MachineListOptions extends Omit<PageOptions, "cursor"> {
  /** Match every selector. Use "env=preview" for equality or "gpu" for key existence. */
  labels?: readonly string[]
}
export type PowerAction = "start" | "stop" | "reboot" | "pause" | "resume" | "wake" | "standby" | "hibernate"

export interface MachineConsoleCursor { incarnation?: string; after?: number }
export interface MachineConsoleOptions extends MachineConsoleCursor { follow?: boolean; signal?: AbortSignal }
interface MachineConsolePage { incarnation: string; next: number; data: string | null; more: boolean }

export class MachinesResource {
  readonly spec: MachineSpecsResource
  constructor(private readonly client: Client) { this.spec = new MachineSpecsResource(client) }
  get files() { return this.client.files }
  get fs() { return this.client.fs }
  get backups() { return this.client.machineBackups }
  get storage() { return this.client.machineStorage }
  get tasks() { return this.client.tasks }
  get execs() { return this.client.execs }
  get agents() { return this.client.agents }
  get automations() { return this.client.automations }
  get computer() { return this.client.computer }
  get ingress() { return this.client.ingress }
  get ports() { return this.client.ports }
  get proxies() { return this.client.proxies }
  get domains() { return this.client.domains }
  get networks() { return this.client.networks }
  get migrations() { return this.client.migrations }
  get checkpoints() { return this.client.snapshots }

  suggestName(existingNames?: Iterable<string>) { return suggestMachineName(existingNames) }
  usage(id: string, signal?: AbortSignal) { return this.client.getMachineMetrics(id, signal) }
  resources(id: string, signal?: AbortSignal) { return this.client.getMachineResources(id, signal) }
  getEgressAllow(id: string, signal?: AbortSignal) { return this.networks.getEgressAllowlist(id, signal) }
  async setEgressAllow(id: string, entries: readonly string[], options?: WriteOptions) {
    const revision = options?.revision ?? (await this.getEgressAllow(id, options?.signal)).revision
    return this.networks.setEgressAllowlist(id, entries, { ...options, revision })
  }
  resize(id: string, patch: ResourcePatch, options?: MachineWriteOptions) {
    return this.client.configureResources(id, patch, options)
  }
  rename(id: string, name: string, options?: MachineWriteOptions) {
    return this.client.renameMachine(id, name, options)
  }
  clone(id: string, childName: string, options?: MachineWriteOptions) {
    return this.client.clone(id, childName, options)
  }
  waitReady(id: string, options?: WaitOptions<Machine>) {
    return observeUntil("machine readiness", id, (signal, previous?: Machine) => this.client.get<Machine>(
      query(machine(id) + "/wait", options?.onUpdate
        ? { until: "change", after_revision: previous ? String(previous.readiness_revision) : "0" } : { until: "ready" }), signal),
      value => value.ready, options, true)
  }
  /** Wait for the platform to verify Exec on the current boot. */
  waitExecReady(id: string, options?: WaitOptions<Machine>) {
    return this.waitForAccess(id, "exec", options)
  }
  /** Wait for the platform to verify SSH on the current boot. */
  waitSSHReady(id: string, options?: WaitOptions<Machine>) {
    return this.waitForAccess(id, "ssh", options)
  }
  /** Wait until the server verifies a capability on the current machine binding. */
  waitCapability(id: string, capability: string, options?: WaitOptions<Machine>) {
    return observeUntil("machine capability", id, signal => this.client.get<Machine>(
      query(machine(id) + "/wait", { until: "capability", capability }), signal), () => true, options, true)
  }
  private waitForAccess(id: string, until: "exec" | "ssh", options?: WaitOptions<Machine>) {
    return observeUntil(`machine ${until} readiness`, id, signal => this.client.get<Machine>(
      query(machine(id) + "/wait", { until }), signal), () => true, options, true)
  }
  lifecycle(id: string, signal?: AbortSignal) { return this.client.getLifecycleStatus(id, signal) }
  setAutoSuspendTimeout(id: string, seconds: number, options?: MachineWriteOptions & { policyRevision?: number }) {
    checkedInteger(seconds, "seconds", 0, 31536000)
    return this.client.updateLifecyclePolicy(id, { auto_standby: seconds > 0, standby_after_seconds: seconds }, options)
  }
  setAutoHibernateTimeout(id: string, seconds: number, options?: MachineWriteOptions & { policyRevision?: number }) {
    checkedInteger(seconds, "seconds", 0, 31536000)
    return this.client.updateLifecyclePolicy(id, { auto_hibernate: seconds > 0, hibernate_after_seconds: seconds }, options)
  }
  setIdleIgnoreOutbound(id: string, enabled: boolean, options?: MachineWriteOptions & { policyRevision?: number }) {
    return this.client.updateLifecyclePolicy(id, { activity: { protect_outbound_connections: !enabled } }, options)
  }
  setDeleteAfter(id: string, rule: SpecDeleteAfter, expected: SpecExpectation, options?: WriteOptions) {
    return this.spec.apply(id, { delete_after: rule }, expected, options)
  }
  setSSH(id: string, enabled: boolean, options: WriteOptions & { revision: number }) {
    return this.ingress.configure(id, { ssh_enabled: enabled }, options)
  }
  setBotProtection(id: string, mode: "on" | "sleep_only" | "off", options: WriteOptions & { revision: number }) {
    return this.ingress.configure(id, { bot_protection: mode }, options)
  }
  /** Discover the create fields for a System template. Remote Workers use platform placement. */
  async systemPlacement(signal?: AbortSignal): Promise<Pick<CreateMachine, "boot_mode" | "runtime_instance_id" | "placement">> {
    let local: string | undefined
    for await (const profile of this.client.listRuntimeProfiles(signal)) {
      const boot = profile.capabilities?.["boot.system"]
      if (!profile.runtime_instance_id || !(boot?.supported || boot?.status === "supported")) continue
      if (profile.worker_id && profile.worker_id !== "local-worker") {
        return { boot_mode: "system", placement: { mode: "auto" } }
      }
      local ??= profile.runtime_instance_id
    }
    if (local) return { boot_mode: "system", runtime_instance_id: local }
    throw new Error("No registered runtime supports boot.system")
  }
  async *logs(id: string, options: MachineConsoleOptions = {}): AsyncGenerator<Uint8Array> {
    const path = machine(id) + "/console"
    const { follow, signal } = options
    let { incarnation = "", after = 0 } = options
    checkedInteger(after, "after")
    if (follow) {
      const response = await this.client.response(query(path, { incarnation, after: String(after), follow: "true" }), { signal })
      if (!response.body) throw new TypeError("Machine console stream has no body")
      const reader = response.body.pipeThrough(new TextDecoderStream()).getReader()
      let buffered = ""
      try {
        for (;;) {
          const { done, value } = await reader.read()
          if (done) return
          buffered += value
          for (let newline = buffered.indexOf("\n"); newline >= 0; newline = buffered.indexOf("\n")) {
            const page = JSON.parse(buffered.slice(0, newline)) as MachineConsolePage
            buffered = buffered.slice(newline + 1)
            if (page.data) yield decodeBytes(page.data)
          }
        }
      } finally {
        await reader.cancel().catch(() => undefined)
        reader.releaseLock()
      }
    }
    for (;;) {
      const page = await this.client.get<MachineConsolePage>(query(path, { incarnation, after: String(after) }), signal)
      if (page.data) yield decodeBytes(page.data)
      if (!page.more) return
      incarnation = page.incarnation
      after = page.next
    }
  }
  async suggestAvailableName(signal?: AbortSignal) {
    return (await this.client.get<{ name: string }>("machines/suggest-name", signal)).name
  }
  create(spec: CreateMachine, options?: WriteOptions) { return this.client.createMachine(spec, options) }
  get(id: string, signal?: AbortSignal) { return this.client.getMachine(id, signal) }
  list(options: MachineListOptions | AbortSignal = {}) {
    const { labels = [], limit = 100, signal } = "aborted" in options ? { signal: options } : options
    return this.client.pages<Machine>(machineLabelQuery(labels), limit, signal)
  }
  listPage({ labels = [], ...options }: MachineListOptions & Pick<PageOptions, "cursor"> = {}) {
    return this.client.page<Machine>(machineLabelQuery(labels), options)
  }
  getLabels(id: string, signal?: AbortSignal) { return this.spec.getLabels(id, signal) }
  addLabels(id: string, labels: Record<string, string>, expected: SpecExpectation, options?: WriteOptions) {
    return this.spec.updateLabels(id, { set: labels }, expected, options)
  }
  removeLabels(id: string, keys: readonly string[], expected: SpecExpectation, options?: WriteOptions) {
    return this.spec.updateLabels(id, { remove: keys }, expected, options)
  }
  power(id: string, action: PowerAction, options?: MachineWriteOptions) {
    return this.client.changePower(id, action, options)
  }
  reboot(id: string, options?: MachineWriteOptions) {
    return this.client.changePower(id, "reboot", options)
  }
  delete(id: string, options?: MachineWriteOptions) { return this.client.deleteMachine(id, options) }
  fork(id: string, name: string, options?: Parameters<Client["fork"]>[2]) {
    return this.client.fork(id, name, options)
  }
  forkBatch(id: string, spec: ForkBatch, options?: MachineWriteOptions) {
    return this.client.forkBatch(id, spec, options)
  }
}

export class OperationsResource {
  constructor(private readonly client: Client) {}
  get(id: string, signal?: AbortSignal) { return this.client.getOperation(id, signal) }
  async guestSelfDelete(receipt: GuestSelfDeleteIntent, signal?: AbortSignal): Promise<Operation> {
    const response = await this.client.response(machine(receipt.machine_id) + "/guest-self-delete-operation", {
      headers: guestSelfDeleteHeaders(receipt), signal,
    })
    return response.json()
  }
  list(signal?: AbortSignal) { return this.client.pages<Operation>("operations", 100, signal) }
  listPage(options?: PageOptions) { return this.client.page<Operation>("operations", options) }
  wait(id: string, options?: WaitOptions<Operation>) { return this.client.waitOperation(id, options) }
  waitSuccess(id: string, options?: WaitOptions<Operation>) {
    return this.client.waitOperationSuccess(id, options)
  }
  cancel(id: string, options?: WriteOptions) { return this.client.cancelOperation(id, options) }
  reconcile(id: string, options?: WriteOptions) {
    return this.client.mutate<Operation>("operations/" + encodeURIComponent(id) + "/reconcile", {}, { ...options, method: "POST" })
  }
}

export interface TaskOutputOptions {
  machineId?: string
  stream?: string
  wait?: boolean
  offset?: number
  limit?: number
  signal?: AbortSignal
}

export interface TaskOutput {
  start: number
  end: number
  next: number
  gap: boolean
  complete: boolean
  dropped: number
  bytes: Uint8Array
}

const taskFinished = new Set<Task["state"]>(["succeeded", "failed", "cancelled", "interrupted"])

async function* outputPages<T extends { next: number; gap?: unknown }>(
  cursor: number, read: (cursor: number) => Promise<T>, complete: (page: T) => boolean,
  stop: (page: T, cursor: number) => boolean,
): AsyncGenerator<T> {
  for (;;) {
    const page = await read(cursor)
    const done = complete(page)
    if (page.next !== cursor || page.gap || done) yield page
    if (done || stop(page, cursor)) return
    cursor = page.next
  }
}

export class TasksResource {
  constructor(private readonly client: Client) {}
  start(id: string, spec: TaskSpec, options?: MachineWriteOptions) { return this.client.startTask(id, spec, options) }
  get(id: string, signal?: AbortSignal) { return this.client.getTask(id, signal) }
  list(id: string, signal?: AbortSignal) { return this.client.pages<Task>(machine(id) + "/tasks", 100, signal) }
  listPage(id: string, options?: PageOptions) { return this.client.page<Task>(machine(id) + "/tasks", options) }
  wait(id: string, options?: WaitOptions<Task> & { machineId?: string }) {
    return observeUntil("task", id, (signal, prior?: Task) => this.client.get<Task>(
      prior ? query(task(id), { after_state: prior.state }) : task(id), signal,
      options?.machineId ? { [guestTargetHeader]: options.machineId } : undefined), value => taskFinished.has(value.state), options, true)
  }
  cancel(id: string, graceSeconds = 5, options?: WriteOptions) {
    return this.client.cancelTask(id, graceSeconds, options)
  }

  async readOutput(id: string, { stream = "stdout", offset = 0, limit = 65536, wait, signal, machineId }: TaskOutputOptions = {}) {
    const output = await this.client.get<Omit<TaskOutput, "bytes"> & { data_base64?: string }>(
      query(task(id) + "/output", {
        ...(wait && { wait: "true" }), stream, offset: String(checkedInteger(offset, "offset")), limit: String(checkedInteger(limit, "limit", 1, 65536)),
      }), signal, machineId ? { [guestTargetHeader]: machineId } : undefined)
    const { data_base64, ...metadata } = output
    const bytes = decodeBytes(data_base64)
    if (!Number.isSafeInteger(output.next) || output.next < offset || (bytes.length && output.next === offset)) {
      throw new Error("Invalid task output cursor")
    }
    return { ...metadata, bytes }
  }

  output(id: string, options: TaskOutputOptions = {}): AsyncGenerator<TaskOutput> {
    return outputPages(options.offset ?? 0, offset => this.readOutput(id, { wait: true, ...options, offset }),
      page => page.complete, page => options.wait === false && !page.bytes.length)
  }
}

export interface ExecSpec {
  argv: string[]
  cwd?: string
  user?: string
  env?: Record<string, string>
  tty?: boolean
  interactive?: boolean
  cols?: number
  rows?: number
  wait_seconds?: number
  timeout_seconds?: number
  foreground?: boolean
}

export interface ExecFrame { stream: "stdout" | "stderr" | "pty"; offset: number; data: string }
export interface ExecSession {
  exec_id: string
  environment_revision?: import("./environment.js").EnvironmentRevision
  machine_id: string
  state: string
  error?: string
  exit_code?: number | null
  output: ExecFrame[]
  next: number
  source_device_id?: string
  source_binding?: "bound" | "unbound"
  retained_from: number
  end: number
  gap?: { from: number; to: number }
  stdin_seq: number
  done: boolean
}

export interface ExecListItem {
  exec_id: string
  machine_id: string
  state: string
  exit_code?: number | null
}

export type ExecOutput = Omit<ExecSession, "output"> & {
  output: (Omit<ExecFrame, "data"> & { bytes: Uint8Array })[]
}
export interface ExecOutputOptions { cursor?: number; limit?: number; wait?: boolean; signal?: AbortSignal }

export class ExecsResource {
  constructor(private readonly client: Client) {}
  start(id: string, spec: ExecSpec, options?: WriteOptions) { return this.client.startExec(id, spec, options) }
  async run(id: string, spec: ExecSpec, { timeoutMs, onUpdate, ...options }: WriteOptions & WaitOptions<ExecSession> = {}) {
    const started = await this.start(id, { ...spec, foreground: true }, options)
    return started.done ? started : this.wait(started.exec_id, { timeoutMs, onUpdate, signal: options.signal, foreground: true })
  }
  get(id: string, signal?: AbortSignal) { return this.client.get<ExecSession>("execs/" + encodeURIComponent(id), signal) }
  list(id: string, signal?: AbortSignal) { return this.client.pages<ExecListItem>(machine(id) + "/execs", 100, signal) }
  listPage(id: string, options?: PageOptions) { return this.client.page<ExecListItem>(machine(id) + "/execs", options) }
  wait(id: string, options?: WaitOptions<ExecSession> & { foreground?: boolean }) {
    const path = "execs/" + encodeURIComponent(id) + (options?.foreground ? "?foreground=true" : "")
    return observeUntil("exec", id, (signal, prior?: ExecSession) => this.client.get<ExecSession>(
      prior ? query(path, { after_state: prior.state }) : path, signal), value => value.done, options, true)
  }
  terminate(id: string, signal?: AbortSignal) { return this.client.terminateExec(id, signal) }

  async readOutput(id: string, { cursor = 0, limit = 65536, wait, signal }: ExecOutputOptions = {}): Promise<ExecOutput> {
    const view = await this.client.get<ExecSession>(query("execs/" + encodeURIComponent(id) + "/output", {
      ...(wait && { wait: "true" }), cursor: String(checkedInteger(cursor, "cursor")), limit: String(checkedInteger(limit, "limit", 1, 512 << 10)),
    }), signal)
    if (!Number.isSafeInteger(view.next) || view.next < cursor || (view.output.length && view.next === cursor)) {
      throw new Error("Invalid exec output cursor")
    }
    return {
      ...view,
      output: view.output.map(({ data, ...frame }) => ({ ...frame, bytes: decodeBytes(data) })),
    }
  }

  output(id: string, options: ExecOutputOptions = {}): AsyncGenerator<ExecOutput> {
    return outputPages(options.cursor ?? 0, cursor => this.readOutput(id, { wait: true, ...options, cursor }),
      page => page.done && page.next >= page.end, (page, cursor) => options.wait === false && page.next === cursor)
  }

  attach(id: string, signal?: AbortSignal, { foreground = false } = {}) {
    const path = "execs/" + encodeURIComponent(id)
    return this.client.browserSocket(path + "/attach" + (foreground ? "?foreground=true" : ""),
      path + "/attach-ticket", "sandbox.terminal.v1", signal)
  }
}

const maxFileSkip = 16 << 20
const maxFileRead = 1 << 20
export const maxUploadBytes = 64 << 20

export interface FileReadOptions { offset?: number; length?: number; signal?: AbortSignal }
export interface FileRead {
  offset: number
  nextOffset: number
  complete: boolean
  bytes: Uint8Array
  source: "http-range" | "live-stream"
}
export type FileUploadOptions = Omit<WriteOptions, "method">

function fileEndpoint(id: string, path: string) { return query(machine(id) + "/files", { path }) }

export class FilesResource {
  constructor(private readonly client: Client) {}

  mkdir: Client["fs"]["mkdir"] = (...args) => this.client.fs.mkdir(...args)
  rename: Client["fs"]["rename"] = (...args) => this.client.fs.rename(...args)
  delete: Client["fs"]["remove"] = (...args) => this.client.fs.remove(...args)
  copy: Client["fs"]["copy"] = (...args) => this.client.fs.copy(...args)
  get v2() { return this.client.fs }
  list(id: string, path?: string, signal?: AbortSignal) { return this.client.listFiles(id, path, signal) }
  listPage(id: string, path?: string, options?: PageOptions) {
    const endpoint = machine(id) + "/files/list"
    return this.client.page<GuestFileEntry>(path === undefined ? endpoint : query(endpoint, { path }), options)
  }
  download(id: string, path: string, signal?: AbortSignal) { return this.client.downloadFile(id, path, signal) }
  upload(id: string, path: string, data: Blob | ReadableStream<Uint8Array>, options?: FileUploadOptions) {
    if (data instanceof Blob && data.size > maxUploadBytes) throw new RangeError("File uploads are limited to 64 MiB")
    return this.client.upload<GuestFileUpload>(fileEndpoint(id, path),
      data instanceof Blob ? data : limitUpload(data), options)
  }

  async read(id: string, path: string, { offset = 0, length = 65536, signal }: FileReadOptions = {}): Promise<FileRead> {
    checkedInteger(offset, "offset", 0, Number.MAX_SAFE_INTEGER - maxFileRead)
    checkedInteger(length, "length", 1, maxFileRead)
    const last = offset + length - 1
    const headers = new Headers({ Range: `bytes=${offset}-${last}` })
    const response = await this.client.response(fileEndpoint(id, path), { headers, signal })
    const reader = response.body?.getReader()
    try {
      let skip = offset
      let total: number | undefined
      const source = response.status === 206 ? "http-range" : "live-stream"
      if (source === "http-range") {
        const range = /^bytes (\d+)-(\d+)\/(\d+|\*)$/.exec(response.headers.get("Content-Range") ?? "")
        if (!range || Number(range[1]) !== offset || Number(range[2]) < offset || Number(range[2]) > last) {
          throw new Error("Invalid file Content-Range")
        }
        total = range[3] === "*" ? undefined : checkedInteger(Number(range[3]), "file size", Number(range[2]) + 1)
        length = Number(range[2]) - offset + 1
        skip = 0
      } else if (skip > maxFileSkip) {
        throw new PlatformError(0, {
          code: "CAPABILITY_UNSUPPORTED", capability: "files.range",
          message: "The live file endpoint supports local offsets up to 16 MiB",
        })
      }
      const bytes = new Uint8Array(length)
      let used = 0
      let complete = !reader
      while (reader && used < length) {
        const next = await reader.read()
        if (next.done) {
          if (source === "http-range") throw new Error("File range ended before all declared bytes arrived")
          complete = true
          break
        }
        const start = Math.min(skip, next.value.length)
        skip -= start
        const selected = next.value.subarray(start, start + length - used)
        bytes.set(selected, used)
        used += selected.length
        const hasRemainder = start + selected.length < next.value.length
        if (hasRemainder && source === "http-range") throw new Error("File response exceeded the declared Content-Range")
        if (hasRemainder) {
          return { offset, nextOffset: offset + used, complete: false, bytes, source }
        }
      }
      if (source === "http-range" && used !== length) {
        throw new Error("File range ended before all declared bytes arrived")
      }
      if (source === "live-stream" && reader && used === length && !complete) {
        complete = (await reader.read()).done
      }
      const nextOffset = offset + used
      return { offset, nextOffset, complete: complete || nextOffset === total, bytes: bytes.subarray(0, used), source }
    } finally {
      if (reader) {
        await reader.cancel().catch(() => {})
        reader.releaseLock()
      }
    }
  }
}

function limitUpload(source: ReadableStream<Uint8Array>) {
  let size = 0
  return source.pipeThrough(new TransformStream<Uint8Array, Uint8Array>({
    transform(chunk, writer) {
      size += chunk.byteLength
      if (size > maxUploadBytes) throw new RangeError("File uploads are limited to 64 MiB")
      writer.enqueue(chunk)
    },
  }))
}
