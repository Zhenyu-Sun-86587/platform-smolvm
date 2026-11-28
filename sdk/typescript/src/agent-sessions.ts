import type { Client, MachineWriteOptions, Operation, WriteOptions } from "./index.js"
import { PlatformError, UnknownWriteError } from "./errors.js"
import { checkedInteger, observeUntil, query } from "./streaming.js"
import type { WaitOptions } from "./streaming.js"
import { pause } from "./transport.js"

export type AgentState = "starting" | "idle" | "running" | "closed" | "failed" | "unknown" | "not_adopted"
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

export type AgentInterrupt = { turn_id: string; message_id?: never } | { message_id: string; turn_id?: never }
export type AgentRunOptions = MachineWriteOptions & {
  timeoutMs?: number
  sessionId?: string
  start?: AgentStart
  keep?: boolean
}

export interface AgentRunResult {
  session_id: string
  operation_id?: string
  request_id: string
  turn: AgentTurn
  reply: string
  kept: boolean
  close_error?: string
}

const path = (id: string) => "agents/" + encodeURIComponent(id)
const machinePath = (id: string) => "machines/" + encodeURIComponent(id) + "/agents"
const unknown = (error: unknown) => error instanceof UnknownWriteError ||
  error instanceof PlatformError && (error.effect === "unknown" || error.code === "OUTCOME_UNKNOWN")
const retryableRead = (error: unknown) => error instanceof TypeError ||
  error instanceof PlatformError && (error.status >= 500 || ["SERVICE_NOT_READY", "OPERATION_IN_PROGRESS"].includes(error.code ?? ""))

async function verify<T>(read: () => Promise<T>, original: unknown, signal?: AbortSignal): Promise<T> {
  try { return await read() } catch { signal?.throwIfAborted(); throw original }
}

export class AgentSessionsResource {
  constructor(private readonly client: Client) {}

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

  async start(machineId: string, spec: AgentStart, options: MachineWriteOptions = {}): Promise<Operation> {
    const current = options.revision === undefined || options.generation === undefined
      ? await this.client.getMachine(machineId, options.signal) : undefined
    return this.client.mutate<Operation>(machinePath(machineId), {
      ...spec, request_id: spec.request_id ?? options.intent?.key ?? crypto.randomUUID(),
      expected_generation: options.generation ?? current?.binding_generation,
    }, { ...options, revision: options.revision ?? current?.revision })
  }

  branch(machineId: string, forkOperationId: string, sourceSessionId: string,
    spec: Omit<AgentStart, "fork_operation_id" | "source_session_id">, options?: MachineWriteOptions) {
    return this.start(machineId, { ...spec, fork_operation_id: forkOperationId, source_session_id: sourceSessionId }, options)
  }

  request(sessionId: string, requestId: string, signal?: AbortSignal) {
    return this.client.get<AgentMessage>(path(sessionId) + "/requests/" + encodeURIComponent(requestId), signal)
  }

  send(sessionId: string, input: AgentSend, options: WriteOptions = {}) {
    return this.client.mutate<AgentMessage>(path(sessionId) + "/messages", {
      ...input, request_id: input.request_id ?? options.intent?.key ?? crypto.randomUUID(),
    }, options)
  }

  turn(sessionId: string, turnId: string, signal?: AbortSignal) {
    return this.client.get<AgentTurn>(path(sessionId) + "/turns/" + encodeURIComponent(turnId), signal)
  }

  eventPage(sessionId: string, afterSeq = 0, signal?: AbortSignal) {
    return this.client.get<AgentEventPage>(query(path(sessionId) + "/events",
      { after_seq: String(checkedInteger(afterSeq, "afterSeq")), limit: "100" }), signal)
  }

  async *events(sessionId: string, { afterSeq = 0, follow = true, signal, onGap }: {
    afterSeq?: number; follow?: boolean; signal?: AbortSignal; onGap?: (resumeAfterSeq: number) => void
  } = {}): AsyncGenerator<AgentEvent> {
    let failures = 0
    for (;;) {
      signal?.throwIfAborted()
      let page: AgentEventPage
      try {
        page = await this.eventPage(sessionId, afterSeq, signal)
        failures = 0
      } catch (error) {
        signal?.throwIfAborted()
        if (!follow || !retryableRead(error) || failures++ >= 5) throw error
        await pause(400, signal)
        continue
      }
      const initial = afterSeq
      if (page.gap) {
        const resume = checkedInteger(page.resume_after_seq ?? page.next_after_seq, "resumeAfterSeq", afterSeq)
        if (!onGap) throw new AgentEventGap(resume)
        onGap(resume)
        afterSeq = resume
      }
      for (const event of page.items) {
        if (event.seq > afterSeq) {
          afterSeq = event.seq
          yield event
        }
      }
      const next = checkedInteger(page.next_after_seq, "nextAfterSeq", afterSeq)
      const advanced = next > initial
      afterSeq = next
      if (page.complete || !follow && !advanced) return
      if (!advanced) await pause(400, signal)
    }
  }

  interrupt(sessionId: string, target: AgentInterrupt, options?: WriteOptions) {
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

  runs(machineId?: string, signal?: AbortSignal) {
    return this.client.pages<AgentRunSummary>(machineId ? query("agent-runs", { machine_id: machineId }) : "agent-runs", 100, signal)
  }

  wait(sessionId: string, requestId: string, options?: WaitOptions<AgentTurn | undefined>): Promise<AgentTurn> {
    let failures = 0
    return observeUntil("agent request", requestId, async signal => {
      try {
        const message = await this.request(sessionId, requestId, signal)
        let turn: AgentTurn | undefined
        if (message.error_code || ["discarded", "cancelled", "rejected"].includes(message.queue_state ?? "")) {
          throw new Error(message.error_code ?? `Agent message was ${message.queue_state}`)
        }
        if (message.target_turn_id) turn = await this.turn(sessionId, message.target_turn_id, signal)
        failures = 0
        return turn
      } catch (error) {
        signal.throwIfAborted()
        if (!retryableRead(error) || failures++ >= 5) throw error
        return undefined
      }
    }, turn => Boolean(turn?.finish_reason), options) as Promise<AgentTurn>
  }

  async run(machineId: string, input: AgentSend, options: AgentRunOptions = {}): Promise<AgentRunResult> {
    const { sessionId, start, keep = false, signal, timeoutMs } = options
    if (sessionId && start) throw new TypeError("A reused agent session cannot accept start settings")
    if (!sessionId && !start) throw new TypeError("Start settings are required for a new agent session")
    if (sessionId && (await this.get(sessionId, signal)).machine_id !== machineId) {
      throw new TypeError("The session belongs to a different machine")
    }
    let id = sessionId
    let operationId: string | undefined
    let sent: AgentMessage | undefined
    const requestId = input.request_id ?? crypto.randomUUID()
    let turn: AgentTurn
    try {
      if (start) {
        const startId = start.request_id ?? options.intent?.key ?? crypto.randomUUID()
        try {
          operationId = (await this.start(machineId, { ...start, request_id: startId }, options)).operation_id
        } catch (error) {
          if (!unknown(error)) throw error
          operationId = (error as UnknownWriteError).operationId ??
            (await verify(() => this.byRequest(machineId, startId, signal), error, signal)).operation_id
          if (!operationId) throw error
        }
        id = (await this.byRequest(machineId, startId, signal)).session_id
        await this.client.waitOperationSuccess(operationId, { timeoutMs, signal })
      }
      if (!id) throw new Error("Agent start returned no session ID")
      try {
        sent = await this.send(id, { ...input, request_id: requestId }, { signal })
      } catch (error) {
        if (!unknown(error)) throw error
        const session = id
        sent = await verify(() => this.request(session, requestId, signal), error, signal)
      }
      turn = await this.wait(id, requestId, { timeoutMs, signal })
    } catch (error) {
      if (id && !sessionId) await this.close(id, false, { signal: AbortSignal.timeout(5000) }).catch(() => {})
      if (id && sessionId && signal?.aborted) {
        const cleanup = AbortSignal.timeout(5000)
        const owned = await this.request(id, requestId, cleanup).catch(() => sent)
        if (owned?.message_id && owned.delivery !== "joined") {
          await this.interrupt(id, { message_id: owned.message_id }, { signal: cleanup }).catch(() => {})
        }
      }
      throw error
    }
    const result: AgentRunResult = {
      session_id: id, operation_id: operationId, request_id: requestId, turn,
      reply: turn.last_reply ?? "", kept: Boolean(keep || sessionId),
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
