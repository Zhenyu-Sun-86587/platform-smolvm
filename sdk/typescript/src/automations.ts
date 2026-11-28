import { machine } from "./index.js"
import type { Client, MachineWriteOptions, PageOptions, TaskOutput, TaskOutputOptions, WriteOptions } from "./index.js"
import type { EnvironmentRevision } from "./environment.js"
import { checkedInteger, decodeBytes, observeUntil, query } from "./streaming.js"
import type { WaitOptions } from "./streaming.js"

export interface AutomationRunRequest {
  entry_path: string
  args?: string[]
  request_id?: string
}

export interface AutomationRun {
  id: string
  machine_id: string
  entry_path: string
  state: string
  operation_id: string
  job_id?: string
  task_id?: string
  exit_code?: number
  error?: string
  generation?: number
  source_hash?: string
  source_device_id?: string
  source_binding?: "bound" | "unbound"
  bindings?: AutomationBinding[]
}

export interface AutomationBinding {
  toolkit: string
  alias?: string
  connection_id?: string
  authorization_url?: string
}

export interface AutomationJob {
  id: string
  machine_id: string
  entry_path: string
  generation: number
  state: string
  source_hash?: string
  source_device_id?: string
  source_binding?: "bound" | "unbound"
  env_revision?: EnvironmentRevision
  bindings: AutomationBinding[] | null
  registrations: {
    id: string; kind: string; spec?: string; toolkit?: string; alias?: string; slug?: string
    schema_hash?: string; config?: unknown; provider_id?: string; next_at?: string
  }[] | null
  attempt: number
  next_attempt_at?: string
  last_run_at?: string
  task_id?: string
  error?: string
  name?: string
}

export interface AutomationDelivery {
  id: string
  event_id: string
  provider_log_id: string
  generation: number
  state: string
  reason: string
  received_at: string
  updated_at: string
}

export interface AutomationLogOptions extends TaskOutputOptions { generation?: number; taskId?: string }
export interface AutomationLogPage extends Omit<TaskOutput, "dropped"> {
  generation: number
  task_id: string
  dropped?: number
}

export interface AutomationDescription {
  state: string
  source_hash: string
  truncated?: boolean
  reason?: string
  name?: string
  document?: {
    name: string; summary: string; trigger_explanation: string; overview: string; behaviour: string; notes: string
    nodes: { id: string; label: string; description: string }[]
    edges: { from: string; to: string }[]
  }
}

const jobs = "automations"
const job = (id: string) => jobs + "/" + encodeURIComponent(id)
const run = (id: string) => "automation-runs/" + encodeURIComponent(id)

export class AutomationsResource {
  constructor(private readonly client: Client) {}

  async start(id: string, spec: AutomationRunRequest, options: MachineWriteOptions = {}) {
    const current = options.revision === undefined || options.generation === undefined
      ? await this.client.getMachine(id, options.signal) : undefined
    const intent = options.intent ?? await this.client.intent(options.signal)
    return this.client.mutate<AutomationRun>(machine(id) + "/automations/run", {
      ...spec, request_id: spec.request_id ?? intent.key,
      expected_generation: options.generation ?? current?.binding_generation,
    }, { ...options, intent, method: "POST", revision: options.revision ?? current?.revision })
  }

  byRequest(machineId: string, requestId: string, signal?: AbortSignal) {
    return this.client.get<AutomationRun>(machine(machineId) + "/automation-runs/by-request/" +
      encodeURIComponent(requestId), signal)
  }

  getRun(id: string, signal?: AbortSignal) { return this.client.get<AutomationRun>(run(id), signal) }
  run(id: string, signal?: AbortSignal) { return this.getRun(id, signal) }

  waitRun(id: string, options?: WaitOptions<AutomationRun>) {
    return observeUntil("automation run", id, signal => this.getRun(id, signal),
      value => !["queued", "running"].includes(value.state), options)
  }

  list(machineId?: string, signal?: AbortSignal) {
    return this.client.pages<AutomationJob>(this.jobsPath(machineId), 100, signal)
  }

  listPage(machineId?: string, options?: PageOptions) {
    return this.client.page<AutomationJob>(this.jobsPath(machineId), options)
  }

  get(id: string, signal?: AbortSignal) { return this.client.get<AutomationJob>(job(id), signal) }

  async deliveries(id: string, signal?: AbortSignal) {
    return (await this.client.get<{ items: AutomationDelivery[] }>(job(id) + "/deliveries", signal)).items
  }

  async restart(id: string, options: WriteOptions = {}) {
    const revision = options.revision ??
      (await this.client.getMachine((await this.get(id, options.signal)).machine_id, options.signal)).revision
    return this.client.mutate<AutomationRun>(job(id) + "/restart", {}, { ...options, method: "POST", revision })
  }

  stop(id: string, options?: WriteOptions) {
    return this.client.mutate<AutomationJob>(job(id) + "/stop", {}, { ...options, method: "POST" })
  }

  remove(id: string, options?: WriteOptions) {
    return this.client.mutate<AutomationJob>(job(id), {}, { ...options, method: "DELETE" })
  }

  description(id: string, signal?: AbortSignal) {
    return this.client.get<AutomationDescription>(job(id) + "/description", signal)
  }

  async descriptions(ids: readonly string[], signal?: AbortSignal) {
    if (ids.length > 24) throw new RangeError("At most 24 jobs can be requested")
    const query = new URLSearchParams()
    ids.forEach(id => query.append("job", id))
    return (await this.client.get<{ items: Record<string, { name?: string; summary?: string }> }>(
      "automation-descriptions?" + query, signal)).items
  }

  rename(id: string, name: string, options?: WriteOptions) {
    return this.client.mutate<{ name: string }>(job(id) + "/description/name", { name }, { ...options, method: "PUT" })
  }

  runLogs(id: string, options?: AutomationLogOptions) { return this.logs(run(id), options) }
  jobLogs(id: string, options?: AutomationLogOptions) { return this.logs(job(id), options) }

  private jobsPath(machineId?: string) {
    return machineId === undefined ? jobs : query(jobs, { machine_id: machineId })
  }

  private async logs(path: string, { stream = "stdout", offset = 0, limit = 65536, generation, taskId, signal }:
    AutomationLogOptions = {}): Promise<AutomationLogPage> {
    const response = await this.client.get<Omit<AutomationLogPage, "bytes"> & { data_base64?: string }>(query(path + "/logs", {
      stream,
      offset: String(checkedInteger(offset, "offset")),
      limit: String(checkedInteger(limit, "limit", 1, 65536)),
      ...(generation === undefined ? {} : { generation: String(checkedInteger(generation, "generation", 1)) }),
      ...(taskId === undefined ? {} : { task_id: taskId }),
    }), signal)
    const { data_base64, ...metadata } = response
    return { ...metadata, bytes: decodeBytes(data_base64) }
  }
}
