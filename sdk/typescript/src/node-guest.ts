import { Client, machine, task } from "./index.js"
import type { MachineWriteOptions, Mutation, Operation, Task, TaskSpec, WriteOptions } from "./index.js"
import { PlatformError } from "./errors.js"
import { NodeGuestLocalBridgeResource } from "./node-local-browser.js"
export type { LocalBrowserConnector, LocalBrowserOptions, LocalCDPBrowser } from "./node-local-browser.js"
import { GuestSelfDeleteUnknownError, guestSelfDeleteHeaders } from "./guest-self-delete.js"
import type { GuestSelfDeleteIntent } from "./guest-self-delete.js"
import { checkedInteger, decodeBytes, query } from "./streaming.js"
import { guestTargetHeader as targetHeader, type ClientOptions, type Fetcher } from "./transport.js"
import { vsockFetch } from "./vsock.js"

const relay = new URL("http://guest-relay")
const bridgeGrantHeader = "X-Guest-Bridge-Grant"
const bridgeProofHeader = "X-Sandbox-Bridge-Source-Proof"
const bridgeAction = "local_bridge.read"

export interface GuestClientOptions extends Omit<ClientOptions, "fetch"> {
  port?: number
  connectTimeoutMs?: number
  python?: string
  /** Trusted attested relay transport. Default uses Linux AF_VSOCK through Python 3.10+. */
  wire?: Fetcher
}

export interface GuestIdentity {
  version: number
  machine_id: string
  worker_id: string
  binding_id: string
  binding_generation: number
  incarnation_id: string
  execution_epoch: number
  expires_at: string
  actions: string[]
}

export interface GuestExecSpec {
  command: string[]
  cwd?: string
  env?: Record<string, string>
  stdin?: string
  timeout_seconds?: number
}

export interface GuestExecResult {
  stdout: Uint8Array
  stderr: Uint8Array
  exit_code: number
}

interface GuestSelector {
  action?: string
  target_machine_id?: string
  session_id?: string
  operation_id?: string
  grant_id?: string
}

interface GuestCredential { token: string; expires_at: string }

function selector(url: URL, method: string, headers: Headers): GuestSelector | undefined {
  const [resource, id, suffix] = url.pathname.slice("/v1/".length).split("/").map(decodeURIComponent)
  if (resource === "operations" && id && method === "GET" && (!suffix || suffix === "wait")) return { operation_id: id }
  if (resource === "tasks" && id && (method === "GET" || suffix === "cancel" && method === "POST")) {
    const target = headers.get(targetHeader)
    if (!target) throw new PlatformError(0, {
      code: "CAPABILITY_UNSUPPORTED", capability: "guest.task",
      message: "Use guestTask, guestTaskOutput or cancelGuestTask with the attested task machine ID",
    })
    return { action: "machine.task", target_machine_id: target }
  }
  if (resource === "guest" && id === "local-bridge") {
    return { action: bridgeAction, grant_id: headers.get(bridgeGrantHeader) ?? undefined }
  }
  if (resource === "guest" && id === "self-delete" && !suffix && method === "POST") {
    return { action: "machine.delete", target_machine_id: headers.get(targetHeader) ?? undefined }
  }
  if (resource === "agents" && id) return { action: "agent.session", session_id: id }
  if (resource === "agent-runs") {
    const machine = url.searchParams.get("machine_id")
    if (!machine) throw new Error("Guest agent history requires a machine ID")
    return { action: "agent.session", target_machine_id: machine }
  }
  if (resource === "machines" && id && (suffix === "agents" || suffix === "agent-harnesses")) {
    return { action: "agent.session", target_machine_id: id }
  }
  if (resource === "machines") {
    if (!id && method === "POST") return { action: "machine.create" }
    if (!id && method === "GET") return { action: "machine.list" }
    let action
    if ((!suffix && method === "DELETE") || (suffix === "stop" && method === "POST")) action = "delete"
    else if ((!suffix || suffix === "wait") && method === "GET") action = "read"
    else if (suffix === "forks" || suffix === "fork-batches") action = "fork"
    else if (suffix === "exec") action = "exec"
    else if (suffix === "tasks") action = "task"
    else if (suffix === "files") action = "files"
    if (action && id) return { action: "machine." + action, target_machine_id: id }
  }
  return undefined
}

class GuestTransport {
  private readonly credentials = new Map<string, GuestCredential>()
  constructor(private readonly wire: Fetcher) {}

  readonly fetch: Fetcher = async (url, init) => {
    if (url.origin !== relay.origin || !url.pathname.startsWith("/v1/")) throw new Error("Invalid Guest relay authority")
    const headers = new Headers(init.headers)
    headers.delete("Authorization")
    const method = init.method ?? "GET"
    const scope = selector(url, method, headers)
    headers.delete(targetHeader)
    headers.delete(bridgeGrantHeader)
    headers.delete(bridgeProofHeader)
    if (scope?.action === bridgeAction) {
      const proof = process.env.SANDBOX_GUEST_BRIDGE_SOURCE_PROOF
      if (proof) headers.set(bridgeProofHeader, proof)
    }
    if (!scope) return this.wire(url, { ...init, headers })
    const key = JSON.stringify(scope)
    const cached = this.credentials.get(key)
    if (!cached || Date.parse(cached.expires_at) <= Date.now() + 2000) {
      const rejected = await this.issue(key, headers, init.signal)
      if (rejected) return rejected
    } else {
      headers.set("Authorization", `Bearer ${cached.token}`)
    }
    const response = await this.wire(url, { ...init, headers })
    if (response.status !== 401) return response
    if (headers.get("Authorization") === `Bearer ${this.credentials.get(key)?.token}`) {
      this.credentials.delete(key)
    }
    if (method !== "GET") return response
    await response.body?.cancel()
    const rejected = await this.issue(key, headers, init.signal)
    if (rejected) return rejected
    return this.wire(url, { ...init, headers })
  }

  private async issue(key: string, headers: Headers, signal?: AbortSignal | null) {
    const response = await this.wire(new URL("/v1/guest/credential", relay), {
      method: "POST", redirect: "error", signal, headers: { "Content-Type": "application/json" }, body: key,
    })
    if (!response.ok) return response
    const value = await response.json() as GuestCredential
    if (!/^sbg_[A-Za-z0-9_-]{43}$/.test(value.token) || !(Date.parse(value.expires_at) > Date.now())) {
      throw new Error("Guest relay returned an invalid credential")
    }
    if (this.credentials.size >= 64) this.credentials.clear()
    this.credentials.set(key, value)
    headers.set("Authorization", `Bearer ${value.token}`)
  }
}

export class GuestClient extends Client {
  readonly localBridge: NodeGuestLocalBridgeResource

  constructor({ port = 6001, connectTimeoutMs = 10000, python = "python3", wire, ...options }: GuestClientOptions = {}) {
    checkedInteger(port, "port", 1, 0xffffffff)
    checkedInteger(connectTimeoutMs, "connectTimeoutMs", 1, 0x7fffffff)
    const transport = new GuestTransport(wire ?? vsockFetch(port, connectTimeoutMs, python))
    super(relay.origin, undefined, { ...options, fetch: transport.fetch })
    this.localBridge = new NodeGuestLocalBridgeResource(this, port)
  }

  identity(signal?: AbortSignal) { return this.get<GuestIdentity>("guest/identity", signal) }
  /** Prepare an intent that management can use even if the Guest exits before its reply. */
  async prepareSelfDelete({ intent, signal }: Pick<WriteOptions, "intent" | "signal"> = {}): Promise<GuestSelfDeleteIntent> {
    const identity = await this.identity(signal)
    const { epoch, key } = intent ?? await this.intent(signal)
    return { machine_id: identity.machine_id, control_epoch: epoch, idempotency_key: key }
  }

  /** Confirm this machine by name and return its accepted delete Operation. */
  async deleteSelf({ confirm, receipt, signal }: {
    confirm: string; receipt: GuestSelfDeleteIntent; signal?: AbortSignal;
  }): Promise<Operation> {
    if (typeof confirm !== "string" || !confirm.trim()) throw new Error("Guest self-delete requires explicit confirmation by machine name")
    const original = { ...receipt }
    signal?.throwIfAborted()
    let response: Response | undefined
    try {
      response = await this.response("guest/self-delete", {
        method: "POST", signal, body: JSON.stringify({ confirm }),
        headers: { ...guestSelfDeleteHeaders(original), "Content-Type": "application/json", [targetHeader]: original.machine_id },
      })
      const op: Operation = await response.json()
      if (response.status !== 202 || op.machine_id !== original.machine_id || op.kind !== "delete" ||
          !op.operation_id || !op.state || response.headers.get("Location") !== `/v1/operations/${op.operation_id}`) {
        throw new Error("Guest relay returned an invalid self-delete receipt")
      }
      return op
    } catch (error) {
      if (error instanceof PlatformError && error.effect !== "unknown" && error.code !== "OUTCOME_UNKNOWN" &&
          (error.status < 500 || error.effect === "none")) throw error
      throw new GuestSelfDeleteUnknownError(original, error, response?.headers.get("Location"))
    }
  }

  create(name: string, options?: WriteOptions) { return this.mutate<Operation>("machines", { name }, options) }
  startGuestTask(id: string, spec: TaskSpec, options?: MachineWriteOptions) { return this.startTask(id, spec, options) }

  async guestExec(id: string, spec: GuestExecSpec, signal?: AbortSignal): Promise<GuestExecResult> {
    const response = await this.response(machine(id) + "/exec", {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(spec), signal,
    })
    const result = await response.json() as { exit_code: number; stdout?: string; stderr?: string }
    return { exit_code: result.exit_code, stdout: decodeBytes(result.stdout), stderr: decodeBytes(result.stderr) }
  }

  async guestTask(id: string, taskId: string, signal?: AbortSignal): Promise<Task> {
    return this.get<Task>(task(taskId), signal, { [targetHeader]: id })
  }

  async guestTaskOutput(id: string, taskId: string, options: import("./resources.js").TaskOutputOptions = {}) {
    return this.tasks.readOutput(taskId, { ...options, machineId: id })
  }

  async cancelGuestTask(machineId: string, taskId: string, graceSeconds = 5, options: WriteOptions = {}) {
    checkedInteger(graceSeconds, "graceSeconds", 0, 300)
    const revision = options.revision ?? (await this.getMachine(machineId, options.signal)).revision
    return this.mutateJSON<Operation>(task(taskId) + "/cancel", { grace_seconds: graceSeconds },
      { ...options, method: "POST", revision }, new Headers({ [targetHeader]: machineId }))
  }

  async recoverOperation(method: string, path: string, intent: Mutation, signal?: AbortSignal): Promise<Operation> {
    const original = path.startsWith("/v1/") ? path : "/v1/" + path.replace(/^\//, "")
    const response = await this.response(query("guest/operation", { method, path: original }), {
      headers: { "If-Control-Epoch": intent.epoch, "Idempotency-Key": intent.key }, signal,
    })
    return response.json()
  }
}
