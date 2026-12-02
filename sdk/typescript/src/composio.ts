import type { Client, Mutation, WriteOptions } from "./index.js"
import { PlatformError } from "./errors.js"
import { observeUntil, query } from "./streaming.js"
import type { WaitOptions } from "./streaming.js"

const base = "integrations/composio"
const segment = encodeURIComponent
const connectionPath = (id: string) => base + "/connections/" + segment(id)
const bindingPath = (machine: string) => base + "/machines/" + segment(machine) + "/bindings"
const executionPath = (id: string) => base + "/executions/" + segment(id)

export interface ComposioConnection {
  id: string
  toolkit: string
  alias: string
  status: "pending" | "active" | "expired" | "canceled" | "failed" | "unknown"
  redirect_url?: string
  connected_account_id?: string
  auth_config_id?: string
  expires_at?: string
  cancellation_pending?: boolean
}

export interface ComposioProject {
  configured: boolean
  base_url?: string
  api_key_configured: boolean
  webhook_secret_configured: boolean
  webhook_url?: string
  subscription_id?: string
}

export interface ComposioProjectConfig {
  base_url?: string
  api_key?: string
  webhook_secret?: string
}

export interface ComposioProjectUsage {
  from: number
  to: number
  entities: Record<string, { unit: string; total_quantity: string; event_count: number }>
  instant_charge_usd: string
}

export interface ComposioBinding {
  machine_id: string
  toolkit: string
  connection_id: string
  alias?: string
  status?: ComposioConnection["status"]
}

export type ComposioSchema = boolean | Record<string, unknown>

export interface ComposioCatalogueEntry {
  slug: string
  name: string
  toolkit: string
  version?: string
  schema_hash: string
}

export interface ComposioCatalogue {
  sdk_version: string
  toolkit: string
  schema_hash: string
  tools: (ComposioCatalogueEntry & { input_schema: ComposioSchema; output_schema?: ComposioSchema })[]
  triggers: (ComposioCatalogueEntry & { config_schema?: ComposioSchema; payload_schema?: ComposioSchema })[]
}

export interface ComposioExecution {
  id: string
  toolkit: string
  tool_slug: string
  connection_id?: string
  schema_hash?: string
  state: "preparing" | "dispatching" | "completed" | "failed" | "blocked" | "not_dispatched" | "unknown"
  effect: "none" | "applied" | "unknown"
  code?: string
  provider_log_id?: string
  provider_request_id?: string
  provider_session_id?: string
  data?: unknown
  updated_at: number
}

export interface ComposioInvokeOptions {
  schemaHash?: string
  intent?: Mutation
  signal?: AbortSignal
}

export class ComposioToolError extends Error {
  constructor(readonly execution: ComposioExecution) {
    super(execution.code ?? (execution.state === "completed" ? "COMPOSIO_RECEIPT_ONLY" : "COMPOSIO_TOOL_" + execution.state.toUpperCase()))
    this.name = "ComposioToolError"
  }
}

export class ComposioExecutionUnknown extends Error {
  constructor(readonly executionId: string, cause: unknown) {
    super(`The tool outcome is unknown. Query execution ${executionId} before submitting a new call.`, { cause })
    this.name = "ComposioExecutionUnknown"
  }
}

export class ComposioResource {
  constructor(private readonly client: Client) {}

  async connections(signal?: AbortSignal) {
    const result: ComposioConnection[] = []
    for await (const item of this.client.pages<ComposioConnection>(base + "/connections", 100, signal)) result.push(item)
    return result
  }

  connection(id: string, signal?: AbortSignal) { return this.client.get<ComposioConnection>(connectionPath(id), signal) }

  connect(toolkit: string, alias: string, options?: WriteOptions) {
    return this.client.mutate<ComposioConnection>(base + "/connections", { toolkit, alias }, options)
  }

  cancelConnection(id: string, options?: WriteOptions) {
    return this.client.mutate<ComposioConnection>(connectionPath(id) + "/cancel", {}, options)
  }

  waitConnection(id: string, options?: WaitOptions<ComposioConnection>) {
    return observeUntil("Composio connection", id, signal => this.connection(id, signal), value => value.status !== "pending", options)
  }

  async bindings(machine: string, signal?: AbortSignal) {
    return (await this.client.get<{ items: ComposioBinding[] }>(bindingPath(machine), signal)).items
  }

  bind(machine: string, toolkit: string, connection: string, options?: WriteOptions) {
    return this.client.mutate<ComposioBinding>(bindingPath(machine) + "/" + segment(toolkit), { connection },
      { ...options, method: "PUT" })
  }

  catalogue(toolkit: string, connection: string, signal?: AbortSignal) {
    return this.client.get<ComposioCatalogue>(query(base + "/catalogue", { toolkit, connection }), signal)
  }

  generateTypes(toolkit: string, connection: string, signal?: AbortSignal) {
    return this.catalogueSource(toolkit, connection, "typescript", signal)
  }

  async catalogueSource(toolkit: string, connection: string, format: "typescript" | "automation-typescript",
    signal?: AbortSignal) {
    const response = await this.client.response(query(base + "/catalogue", { toolkit, connection, format }), { signal })
    return response.text()
  }

  project(signal?: AbortSignal) {
    return this.client.get<ComposioProject>(base + "/project", signal)
  }

  projectUsage(signal?: AbortSignal) {
    return this.client.get<ComposioProjectUsage>(base + "/project/usage", signal)
  }

  configureProject(config: ComposioProjectConfig, options?: WriteOptions) {
    return this.client.mutate<ComposioProject>(base + "/project", config, { ...options, method: "PUT" })
  }

  setWebhook(url: string, options?: WriteOptions) {
    return this.client.mutate<ComposioProject>(base + "/project/webhook", { url }, { ...options, method: "PUT" })
  }

  execution(id: string, signal?: AbortSignal) {
    return this.client.get<ComposioExecution>(executionPath(id), signal)
  }

  providerLog(id: string, signal?: AbortSignal) {
    return this.client.get<{ id: string; status: string; timestamp: string }>(executionPath(id) + "/provider-log", signal)
  }

  async execute(toolkit: string, slug: string, connection: string, args: object,
    options: ComposioInvokeOptions = {}): Promise<ComposioExecution> {
    const { signal } = options
    const intent = options.intent ?? await this.client.intent(signal)
    signal?.throwIfAborted()
    const path = base + "/tools/" + segment(slug) + "/execute"
    const request: RequestInit = {
      method: "POST", signal, redirect: "error",
      headers: {
        "Content-Type": "application/json",
        "If-Control-Epoch": intent.epoch,
        "Idempotency-Key": intent.key,
      },
      body: JSON.stringify({ toolkit, connection, schema_hash: options.schemaHash, arguments: args }),
    }
    try {
      return await (await this.client.response(path, request)).json()
    } catch (error) {
      if (error instanceof PlatformError && error.status < 500 && error.effect !== "unknown") throw error
      throw new ComposioExecutionUnknown(intent.key, error)
    }
  }

  async invoke<T = unknown>(toolkit: string, slug: string, connection: string, args: object,
    options: ComposioInvokeOptions = {}) {
    const execution = await this.execute(toolkit, slug, connection, args, options)
    if (execution.state === "unknown" || execution.state === "dispatching") {
      throw new ComposioExecutionUnknown(execution.id, new ComposioToolError(execution))
    }
    if (execution.state !== "completed" || execution.code || execution.data === undefined) throw new ComposioToolError(execution)
    return { data: execution.data as T, execution }
  }
}
