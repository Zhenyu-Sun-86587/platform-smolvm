import type { Client, ErrorDetail, MachineWriteOptions, Operation, WriteOptions } from "./index.js"
import { PlatformError, UnknownWriteError } from "./errors.js"
import { checkedInteger, observeUntil, query } from "./streaming.js"
import type { WaitOptions } from "./streaming.js"
import { pause } from "./transport.js"

export type AgentState = "starting" | "idle" | "running" | "dormant" | "closed" | "failed" | "unknown" | "not_adopted"
export type AgentFinishReason = "done" | "interrupted" | "timeout" | "max_steps" | "max_tokens" | "refused" | "failed" | "unknown"
export type AgentDelivery = "started" | "queued" | "joined" | "queued_fallback" | "unknown"

export interface AgentStart {
  harness: string
  model?: string
  effort?: string
  cwd?: string
  account_id?: string
  guest_account?: boolean
  instructions?: string
  max_steps?: number
  idle_reclaim?: boolean
  env?: Record<string, string>
  request_id?: string
  fork_operation_id?: string
  source_session_id?: string
}

export interface AgentSession {
  session_id: string
  request_id: string
  operation_id?: string
  machine_id: string
  binding_generation: number
  execution_epoch?: number
  task_id?: string
  source_device_id?: string
  source_binding?: "bound" | "unbound"
  harness: string
  harness_version?: string
  provider_session_id?: string
  model?: string
  effort?: string
  cwd?: string
  account_id?: string
  state: AgentState
  active_turn_id?: string
  queued?: number
  last_seq?: number
  background_count?: number
  close_when_done?: boolean
  rex_session_id?: string
  rex_block_id?: string
  rex_error?: string
  error_code?: string
  fork_operation_id?: string
  source_session_id?: string
  source_machine_id?: string
  vm_capture_id?: string
  vm_captured_at?: string
  boundary?: { provider_session_id: string; provider_turn_id: string; seq: number; completed_at: string }
  created_at: string
  updated_at: string
}

export interface AgentSend {
  input: string
  when?: "now" | "next"
  request_id?: string
  timeout_secs?: number
  max_steps?: number
}

export interface AgentMessage {
  message_id?: string
  request_id: string
  delivery: AgentDelivery
  target_turn_id?: string
  queue_state?: string
  accepted_at?: string
  error_code?: string
}

export interface AgentTurn {
  turn_id: string
  finish_reason?: AgentFinishReason
  last_reply?: string
  usage?: Record<string, number>
  finished_at?: string
}

export interface AgentEvent {
  seq: number
  turn_id?: string
  time?: string
  type: string
  payload?: unknown
}

export interface AgentEventPage {
  items: AgentEvent[]
  next_after_seq: number
  gap?: boolean
  resume_after_seq?: number
  complete?: boolean
  error?: ErrorDetail & { status: number }
}

export interface AgentRunSummary {
  summary_id: string
  session_id: string
  machine_id: string
  turn_id: string
  harness: string
  model?: string
  finish_reason: AgentFinishReason
  finished_at: string
  duration_ms?: number
  usage?: Record<string, number>
  has_error?: boolean
}

export interface AgentRunFilters {
  machineId?: string
  sessionId?: string
  since?: string | Date
}

export interface HarnessDescriptor {
  harness: string
  installed_version?: string
  protocol_revision?: string
  available: boolean
  auth_state?: string
  reason?: string
  models?: unknown[]
  mid_turn_input?: boolean
  auth_modes?: string[]
  fork_boundary_capability?: boolean
}

export type AgentLoginProvider = "codex" | "claude" | "claude-code" | "antigravity"
export type AgentLoginMethod = "device_code" | "oauth_pkce"

export interface AgentLoginFlow {
  provider: AgentLoginProvider
  flow_id: string
  method: AgentLoginMethod
  authorize_url?: string
  verification_uri?: string
  user_code?: string
  expires_in: number
  interval?: number
}

export interface AgentAccountMachineSync {
  machine_id: string
  machine_name: string
  account_id?: string
  account_label?: string
  account_email?: string
  synced: boolean
  error?: string
}

export interface AgentAccountOption {
  account_id: string
  label: string
  account_email: string
  plan_label: string
  auth_method: string
  is_default: boolean
}

export interface AgentLoginAccount {
  account_id: string
  provider: AgentLoginProvider
  label: string
  account_email: string
  plan_label: string
  auth_method: string
  is_default: boolean
  expires_at?: string | null
  updated_at?: string | null
  last_synced_at?: string | null
  synced_machine_count: number
  assigned_machine_ids: string[]
  synced_machines: AgentAccountMachineSync[]
  sync_errors: AgentAccountMachineSync[]
}

export interface AgentLoginStatus {
  provider: AgentLoginProvider
  connected: boolean
  default_account_id?: string
  account_count?: number
  account_email: string
  plan_label?: string
  auth_method: string
  auto_sync: boolean
  supported_methods: string[]
  accounts?: AgentLoginAccount[]
}

export type AgentMachineAssignmentMode = "default" | "account" | "disabled"

export interface MachineAgentAuthStatus {
  provider: AgentLoginProvider
  account_connected: boolean
  account_id?: string
  account_label?: string
  account_email: string
  assignment_mode: AgentMachineAssignmentMode
  assigned_account_id?: string
  synced: boolean
  synced_at?: string | null
  last_error: string
  target_paths: string[]
  available_accounts: AgentAccountOption[]
}

export interface MachineAgentAuthResponse {
  machine_id: string
  items: MachineAgentAuthStatus[]
  results?: AgentAccountMachineSync[]
}

const loginProvider = (provider: AgentLoginProvider) => provider === "claude" ? "claude-code" : provider

const loginPath = (provider: AgentLoginProvider) => "agent-accounts/" + encodeURIComponent(loginProvider(provider))

const loginAccountPath = (provider: AgentLoginProvider, accountId: string) =>
  loginPath(provider) + "/" + encodeURIComponent(accountId)

interface PendingAgentLogin {
  status: "pending"
  interval: number
}

export type AgentInterrupt =
  | { clear_queue?: boolean; turn_id?: never; message_id?: never }
  | { turn_id: string; message_id?: never; clear_queue?: never }
  | { message_id: string; turn_id?: never; clear_queue?: never }
export type AgentStartOptions = MachineWriteOptions & {
  timeoutMs?: number
}
export type AgentRunOptions = AgentStartOptions & {
  sessionId?: string
  start?: AgentStart
  keep?: boolean
  onEvent?: (event: AgentEvent) => void | Promise<void>
}

export interface AgentEventOptions {
  afterSeq?: number
  follow?: boolean
  signal?: AbortSignal
  onGap?: (resumeAfterSeq: number) => void
}

export interface AgentRunResult {
  session_id: string
  operation_id?: string
  request_id: string
  turn: AgentTurn
  reason: AgentFinishReason
  reply: string
  kept: boolean
  close_error?: string
}

class AgentEventStreamError extends PlatformError {}

const agentEventStream = "application/x-ndjson"
const path = (id: string) => "agents/" + encodeURIComponent(id)
const machinePath = (id: string) => "machines/" + encodeURIComponent(id) + "/agents"
const unknown = (error: unknown) => error instanceof UnknownWriteError ||
  error instanceof PlatformError && (error.effect === "unknown" || error.code === "OUTCOME_UNKNOWN")
const retryableRead = (error: unknown) => error instanceof TypeError ||
  error instanceof PlatformError && (error.status >= 500 || ["SERVICE_NOT_READY", "OPERATION_IN_PROGRESS"].includes(error.code ?? ""))
const closed = new Set<AgentState>(["closed", "failed", "not_adopted"])

function targetTurn(message: AgentMessage) {
  if (message.error_code || ["discarded", "cancelled", "rejected"].includes(message.queue_state ?? "")) {
    throw new Error(message.error_code ?? `Agent message was ${message.queue_state}`)
  }
  return message.target_turn_id
}

async function verify<T>(read: () => Promise<T>, original: unknown, signal?: AbortSignal): Promise<T> {
  try { return await read() } catch { signal?.throwIfAborted(); throw original }
}

export class AgentSessionsResource {
  constructor(private readonly client: Client) {}

  startLogin(
    provider: AgentLoginProvider,
    options: Omit<WriteOptions, "method"> & { method?: AgentLoginMethod; label?: string; accountId?: string } = {},
  ) {
    const { method = provider === "codex" ? "device_code" : "oauth_pkce", label, accountId, ...write } = options
    const body: Record<string, unknown> = { method }
    if (label !== undefined) body.label = label
    if (accountId !== undefined) body.account_id = accountId
    return this.client.mutate<AgentLoginFlow>(loginPath(provider) + "/start", body, write)
  }

  listLogins(signal?: AbortSignal) {
    return this.client.get<{ items: AgentLoginStatus[] }>("agent-accounts", signal)
  }

  async getLogin(provider: AgentLoginProvider, signal?: AbortSignal): Promise<AgentLoginStatus> {
    const { items } = await this.client.get<{ items: AgentLoginStatus[] }>("agent-accounts", signal)
    const status = items.find(item => item.provider === loginProvider(provider))
    if (!status) throw new RangeError("Unknown Agent subscription provider: " + provider)
    return status
  }

  completeLogin(
    provider: AgentLoginProvider,
    flowId: string,
    code: string,
    options?: Omit<WriteOptions, "method"> & { label?: string; accountId?: string; autoSync?: boolean; setDefault?: boolean },
  ) {
    const { label, accountId, autoSync, setDefault, ...write } = options ?? {}
    const body: Record<string, unknown> = { flow_id: flowId, code }
    if (label !== undefined) body.label = label
    if (accountId !== undefined) body.account_id = accountId
    if (autoSync !== undefined) body.auto_sync = autoSync
    if (setDefault !== undefined) body.set_default = setDefault
    return this.client.mutate<AgentLoginStatus>(loginPath(provider) + "/complete", body, write)
  }

  importLogin(
    provider: AgentLoginProvider,
    input: { credentialsJson?: unknown; setupToken?: string; accountEmail?: string; label?: string; accountId?: string; autoSync?: boolean; setDefault?: boolean },
    options?: Omit<WriteOptions, "method">,
  ) {
    const body: Record<string, unknown> = input.setupToken !== undefined
      ? { method: "setup_token", setup_token: input.setupToken, ...(input.accountEmail ? { account_email: input.accountEmail } : {}) }
      : { method: "import", credentials_json: input.credentialsJson }
    if (input.label !== undefined) body.label = input.label
    if (input.accountId !== undefined) body.account_id = input.accountId
    if (input.autoSync !== undefined) body.auto_sync = input.autoSync
    if (input.setDefault !== undefined) body.set_default = input.setDefault
    return this.client.mutate<AgentLoginStatus>(loginPath(provider) + "/complete", body, options)
  }

  waitForLogin(
    provider: "codex",
    flowId: string,
    options: Omit<WriteOptions, "method"> & { timeoutMs?: number; label?: string; accountId?: string; autoSync?: boolean; setDefault?: boolean } = {},
  ): Promise<AgentLoginStatus> {
    if (provider !== "codex") throw new TypeError("Device authorization wait is only available for Codex")
    const { label, accountId, autoSync, setDefault, ...rest } = options
    const body: Record<string, unknown> = { flow_id: flowId }
    if (label !== undefined) body.label = label
    if (accountId !== undefined) body.account_id = accountId
    if (autoSync !== undefined) body.auto_sync = autoSync
    if (setDefault !== undefined) body.set_default = setDefault
    return observeUntil<AgentLoginStatus | PendingAgentLogin>("agent login", flowId, async (signal, previous) => {
      if (previous && "status" in previous) await pause(1000 * Math.max(1, previous.interval ?? 1), signal)
      return this.client.mutate("agent-accounts/codex/poll", body, { ...rest, signal })
    }, state => !("status" in state), { timeoutMs: options.timeoutMs ?? 900000, signal: options.signal }, true) as Promise<AgentLoginStatus>
  }

  updateLogin(
    provider: AgentLoginProvider,
    patch: { autoSync?: boolean; defaultAccountId?: string },
    options?: Omit<WriteOptions, "method">,
  ) {
    const body: Record<string, unknown> = {}
    if (patch.autoSync !== undefined) body.auto_sync = patch.autoSync
    if (patch.defaultAccountId !== undefined) body.default_account_id = patch.defaultAccountId
    return this.client.mutate<AgentLoginStatus>(loginPath(provider), body, { ...options, method: "PATCH" })
  }

  updateLoginAccount(
    provider: AgentLoginProvider,
    accountId: string,
    patch: { label?: string; isDefault?: boolean },
    options?: Omit<WriteOptions, "method">,
  ) {
    const body: Record<string, unknown> = {}
    if (patch.label !== undefined) body.label = patch.label
    if (patch.isDefault !== undefined) body.is_default = patch.isDefault
    return this.client.mutate<AgentLoginStatus>(loginAccountPath(provider, accountId), body, { ...options, method: "PATCH" })
  }

  deployLoginAccount(
    provider: AgentLoginProvider,
    accountId: string,
    target: { machineId?: string; machineIds?: string[]; allMachines?: boolean; assign?: boolean } = {},
    options?: Omit<WriteOptions, "method">,
  ) {
    const body: Record<string, unknown> = {}
    if (target.machineId !== undefined) body.machine_id = target.machineId
    if (target.machineIds !== undefined) body.machine_ids = target.machineIds
    if (target.allMachines) body.all_machines = true
    if (target.assign !== undefined) body.assign = target.assign
    return this.client.mutate<{ provider: AgentLoginProvider; account_id: string; results: AgentAccountMachineSync[] }>(
      loginAccountPath(provider, accountId) + "/sync", body, options)
  }

  logout(provider: AgentLoginProvider, options?: Omit<WriteOptions, "method"> & { accountId?: string }) {
    const { accountId, ...write } = options ?? {}
    const endpoint = accountId ? loginAccountPath(provider, accountId) : loginPath(provider)
    return this.client.mutate<{ provider: AgentLoginProvider; account_id?: string; disconnected: boolean; summary?: AgentLoginStatus }>(
      endpoint, {}, { ...write, method: "DELETE" })
  }

  getMachineAuth(machineId: string, signal?: AbortSignal) {
    return this.client.get<MachineAgentAuthResponse>("machines/" + encodeURIComponent(machineId) + "/agent-auth", signal)
  }

  assignMachineAuth(
    machineId: string,
    provider: AgentLoginProvider,
    assignment: { mode?: AgentMachineAssignmentMode; accountId?: string; sync?: boolean },
    options?: Omit<WriteOptions, "method">,
  ) {
    const mode = assignment.mode ?? (assignment.accountId ? "account" : "default")
    const body: Record<string, unknown> = { mode, sync: assignment.sync ?? true }
    if (assignment.accountId !== undefined) body.account_id = assignment.accountId
    return this.client.mutate<MachineAgentAuthResponse>(
      "machines/" + encodeURIComponent(machineId) + "/agent-auth/" + encodeURIComponent(loginProvider(provider)),
      body,
      { ...options, method: "PUT" },
    )
  }

  syncMachineAuth(
    machineId: string,
    target: { provider?: AgentLoginProvider; accountId?: string } = {},
    options?: Omit<WriteOptions, "method">,
  ) {
    const body: Record<string, unknown> = {}
    if (target.provider !== undefined) body.provider = loginProvider(target.provider)
    if (target.accountId !== undefined) body.account_id = target.accountId
    return this.client.mutate<MachineAgentAuthResponse>(
      "machines/" + encodeURIComponent(machineId) + "/agent-auth/sync", body, options)
  }

  list(machineId: string, signal?: AbortSignal) {
    return this.client.pages<AgentSession>(machinePath(machineId), 100, signal)
  }

  harnesses(machineId: string, signal?: AbortSignal) {
    return this.client.get<{ items: HarnessDescriptor[] }>("machines/" + encodeURIComponent(machineId) + "/agent-harnesses", signal)
  }

  get(sessionId: string, signal?: AbortSignal) {
    return this.client.get<AgentSession>(path(sessionId), signal)
  }

  byRequest(machineId: string, requestId: string, signal?: AbortSignal) {
    return this.client.get<AgentSession>(machinePath(machineId) + "/by-request/" + encodeURIComponent(requestId), signal)
  }

  /** Submit the durable start operation and return its receipt immediately. */
  async startOperation(machineId: string, spec: AgentStart, options: MachineWriteOptions = {}): Promise<Operation> {
    const current = options.revision === undefined || options.generation === undefined
      ? await this.client.getMachine(machineId, options.signal) : undefined
    return this.client.mutate<Operation>(machinePath(machineId), {
      ...spec, request_id: spec.request_id ?? options.intent?.key ?? crypto.randomUUID(),
      expected_generation: options.generation ?? current?.binding_generation,
    }, { ...options, revision: options.revision ?? current?.revision })
  }

  /** Start a session and wait until it can receive its first message. */
  async start(machineId: string, spec: AgentStart, { timeoutMs, ...options }: AgentStartOptions = {}): Promise<AgentSession> {
    const requestId = spec.request_id ?? options.intent?.key ?? crypto.randomUUID()
    const { signal } = options
    let operationId: string | undefined
    try {
      operationId = (await this.startOperation(machineId, { ...spec, request_id: requestId }, options)).operation_id
    } catch (error) {
      if (!unknown(error)) throw error
      operationId = (error as PlatformError).operationId ??
        (await verify(() => this.byRequest(machineId, requestId, signal), error, signal)).operation_id
      if (!operationId) throw error
    }
    if (!operationId) throw new Error("Agent start returned no operation receipt")
    const receipt = operationId
    let committed = false
    return observeUntil("agent session", requestId, async observe => {
      if (!committed) {
        await this.client.waitOperationSuccess(receipt, { timeoutMs: 0, signal: observe })
        committed = true
      }
      const session = await this.byRequest(machineId, requestId, observe)
      if (!session.session_id || session.operation_id !== receipt) throw new Error("Agent start returned a different session receipt")
      if (closed.has(session.state)) throw new Error(session.error_code ?? `Agent session is ${session.state}`)
      return session
    }, session => session.state === "idle" || session.state === "running", { timeoutMs, signal })
  }

  branch(machineId: string, forkOperationId: string, sourceSessionId: string,
    spec: Omit<AgentStart, "fork_operation_id" | "source_session_id">, options?: MachineWriteOptions) {
    return this.startOperation(machineId, { ...spec, fork_operation_id: forkOperationId, source_session_id: sourceSessionId }, options)
  }

  request(sessionId: string, requestId: string, signal?: AbortSignal) {
    return this.client.get<AgentMessage>(path(sessionId) + "/requests/" + encodeURIComponent(requestId), signal)
  }

  async send(sessionId: string, input: AgentSend, options: WriteOptions = {}): Promise<AgentMessage> {
    const requestId = input.request_id ?? options.intent?.key ?? crypto.randomUUID()
    try {
      return await this.client.mutate<AgentMessage>(path(sessionId) + "/messages", { ...input, request_id: requestId }, options)
    } catch (error) {
      if (!unknown(error)) throw error
      return verify(() => this.request(sessionId, requestId, options.signal), error, options.signal)
    }
  }

  turn(sessionId: string, turnId: string, signal?: AbortSignal) {
    return this.client.get<AgentTurn>(path(sessionId) + "/turns/" + encodeURIComponent(turnId), signal)
  }

  eventPage(sessionId: string, afterSeq = 0, signal?: AbortSignal) {
    return this.client.get<AgentEventPage>(query(path(sessionId) + "/events",
      { after_seq: String(checkedInteger(afterSeq, "afterSeq")), limit: "100" }), signal)
  }

  watch(sessionId: string, options: Omit<AgentEventOptions, "follow"> = {}) {
    return this.events(sessionId, { ...options, follow: true })
  }

  private async *eventPages(sessionId: string, afterSeq: number, follow: boolean, signal?: AbortSignal) {
    if (!follow) {
      yield await this.eventPage(sessionId, afterSeq, signal)
      return
    }
    const route = query(path(sessionId) + "/events", { after_seq: String(checkedInteger(afterSeq, "afterSeq")) })
    const response = await this.client.response(route, { headers: { Accept: agentEventStream }, signal })
    if (response.headers.get("Content-Type") !== agentEventStream) {
      yield await response.json() as AgentEventPage
      return
    }
    if (!response.body) throw new Error("Agent event stream has no body")
    const reader = response.body.pipeThrough(new TextDecoderStream()).getReader()
    let pending = ""
    try {
      for (;;) {
        const { value, done } = await reader.read()
        if (done) throw new TypeError("Agent event stream closed before completion")
        pending += value
        let newline = pending.indexOf("\n")
        while (newline >= 0) {
          const line = pending.slice(0, newline)
          pending = pending.slice(newline + 1)
          if (line.trim()) yield JSON.parse(line) as AgentEventPage
          newline = pending.indexOf("\n")
        }
      }
    } finally {
      await reader.cancel().catch(() => {})
      reader.releaseLock()
    }
  }

  async *events(sessionId: string, { afterSeq = 0, follow = true, signal, onGap }: AgentEventOptions = {}): AsyncGenerator<AgentEvent> {
    let failures = 0
    for (;;) {
      signal?.throwIfAborted()
      const initial = afterSeq
      try {
        for await (const page of this.eventPages(sessionId, afterSeq, follow, signal)) {
          if (page.error) throw new AgentEventStreamError(page.error.status, page.error)
          if (page.next_after_seq > afterSeq) failures = 0
          if (page.gap) {
            const resume = checkedInteger(page.resume_after_seq ?? page.next_after_seq, "resumeAfterSeq", afterSeq)
            if (!onGap) throw new AgentEventGap(resume)
            onGap(resume)
            afterSeq = resume
          }
          for (const event of page.items) {
            signal?.throwIfAborted()
            if (event.seq > afterSeq) {
              afterSeq = event.seq
              yield event
            }
          }
          afterSeq = checkedInteger(page.next_after_seq, "nextAfterSeq", afterSeq)
          if (page.complete) return
        }
      } catch (error) {
        signal?.throwIfAborted()
        if (error instanceof AgentEventStreamError || !follow || !retryableRead(error) || failures++ >= 5) throw error
      }
      if (!follow && afterSeq === initial) return
      if (follow && afterSeq === initial) await pause(400, signal)
    }
  }

  interrupt(sessionId: string, target: AgentInterrupt = {}, options?: WriteOptions) {
    return this.client.mutate<AgentSession>(path(sessionId) + "/interrupt", target, options)
  }

  respond(sessionId: string, providerRequestId: string, response: Record<string, unknown>, options?: WriteOptions) {
    return this.client.mutate<AgentSession>(path(sessionId) + "/respond", {
      provider_request_id: providerRequestId, response,
    }, options)
  }

  close(sessionId: string, whenDone = false, options?: WriteOptions) {
    return this.client.mutate<AgentSession>(path(sessionId) + "/close", { when_done: whenDone }, options)
  }

  runs(machineIdOrFilters?: string | AgentRunFilters, signal?: AbortSignal) {
    const { machineId, sessionId, since } = typeof machineIdOrFilters === "string"
      ? { machineId: machineIdOrFilters } : machineIdOrFilters ?? {}
    const filters: Record<string, string> = {}
    if (machineId) filters.machine_id = machineId
    if (sessionId) filters.session_id = sessionId
    if (since) filters.since = since instanceof Date ? since.toISOString() : since
    return this.client.pages<AgentRunSummary>(Object.keys(filters).length ? query("agent-runs", filters) : "agent-runs", 100, signal)
  }

  history(machineIdOrFilters?: string | AgentRunFilters, signal?: AbortSignal) {
    return this.runs(machineIdOrFilters, signal)
  }

  wait(sessionId: string, requestId: string, options?: WaitOptions<AgentTurn | undefined>): Promise<AgentTurn> {
    let failures = 0
    return observeUntil("agent request", requestId, async signal => {
      try {
        const message = await this.request(sessionId, requestId, signal)
        const target = targetTurn(message)
        const turn = target ? await this.turn(sessionId, target, signal) : undefined
        failures = 0
        return turn
      } catch (error) {
        signal.throwIfAborted()
        if (!retryableRead(error) || failures++ >= 5) throw error
        return undefined
      }
    }, turn => Boolean(turn?.finish_reason), options) as Promise<AgentTurn>
  }

  private waitWithEvents(sessionId: string, sent: AgentMessage, afterSeq: number,
    onEvent: NonNullable<AgentRunOptions["onEvent"]>, options: WaitOptions<AgentTurn>): Promise<AgentTurn> {
    const requestId = sent.request_id
    return observeUntil("agent request", requestId, async signal => {
      let target = targetTurn(sent)
      while (!target) {
        target = targetTurn(await this.request(sessionId, requestId, signal))
        if (!target) await pause(350, signal)
      }
      const before = await this.turn(sessionId, target, signal)
      for await (const event of this.events(sessionId, { afterSeq, follow: !before.finish_reason, signal })) {
        if (event.turn_id === target) {
          await onEvent(event)
          if (event.type === "turn.finished") break
        }
      }
      const turn = before.finish_reason ? before : await this.turn(sessionId, target, signal)
      if (!turn.finish_reason) throw new Error("Agent event stream ended before the turn completed")
      return turn
    }, () => true, options, true)
  }

  async run(machineId: string, input: AgentSend, options: AgentRunOptions = {}): Promise<AgentRunResult> {
    const { sessionId, start, keep = false, signal, timeoutMs, onEvent } = options
    if (sessionId && start) throw new TypeError("A reused agent session cannot accept start settings")
    if (!sessionId && !start) throw new TypeError("Start settings are required for a new agent session")
    let afterSeq = 0
    if (sessionId) {
      const current = await this.get(sessionId, signal)
      afterSeq = current.last_seq ?? 0
      if (current.machine_id !== machineId) throw new TypeError("The session belongs to a different machine")
      if (closed.has(current.state)) throw new Error(current.error_code ?? `Agent session is ${current.state}`)
    }
    const close = !sessionId && !keep
    const startId = start && (start.request_id ?? options.intent?.key ?? crypto.randomUUID())
    let id = sessionId
    let operationId: string | undefined
    let sent: AgentMessage | undefined
    const requestId = input.request_id ?? crypto.randomUUID()
    let turn: AgentTurn
    try {
      if (start && startId) {
        const session = await this.start(machineId, { ...start, request_id: startId }, options)
        id = session.session_id
        operationId = session.operation_id
        afterSeq = session.last_seq ?? 0
      }
      if (!id) throw new Error("Agent start returned no session ID")
      sent = await this.send(id, { ...input, request_id: requestId }, { signal })
      turn = onEvent
        ? await this.waitWithEvents(id, sent, afterSeq, onEvent, { timeoutMs, signal })
        : await this.wait(id, requestId, { timeoutMs, signal })
    } catch (error) {
      const cleanup = AbortSignal.timeout(5000)
      if (close && !id && startId) {
        id = (await this.byRequest(machineId, startId, cleanup).catch(() => undefined))?.session_id
      }
      if (id && close) await this.close(id, false, { signal: cleanup }).catch(() => {})
      if (id && !close && signal?.aborted) {
        const owned = await this.request(id, requestId, cleanup).catch(() => sent)
        if (owned?.message_id && owned.delivery !== "joined") {
          await this.interrupt(id, { message_id: owned.message_id }, { signal: cleanup }).catch(() => {})
        }
      }
      throw error
    }
    const result: AgentRunResult = {
      session_id: id, operation_id: operationId, request_id: requestId, turn,
      reason: turn.finish_reason ?? "unknown", reply: turn.last_reply ?? "", kept: !close,
    }
    if (!result.kept) {
      try {
        await this.close(id, true, { signal })
      } catch (error) {
        result.kept = true
        result.close_error = error instanceof Error ? error.message : String(error)
      }
    }
    return result
  }
}

export class AgentEventGap extends Error {
  constructor(readonly resumeAfterSeq: number) {
    super(`Agent events resume after sequence ${resumeAfterSeq}`)
    this.name = "AgentEventGap"
  }
}
