import type { Client, CreateMachine, Machine, Operation, WriteOptions } from "./index.js"
import type { EnvironmentRevision } from "./environment.js"
import type { PageOptions } from "./resources.js"
import { PlatformError } from "./errors.js"

export type SpecSize = {
  cpu_count?: number
  memory_mib?: number
  storage_gib?: number
  overlay_gib?: number
}
export type SpecDeleteAfter = { seconds: number; cron?: never } | { cron: string; seconds?: never }
export type SpecAgent = "claude-code" | "codex" | "antigravity"
export type MachineSpec = {
  version: 1
  base?: string
  size?: SpecSize
  env?: Record<string, string>
  secrets?: Record<string, string>
  labels?: Record<string, string>
  connections?: Record<string, string>
  agents?: SpecAgent[]
  networks?: string[]
  isolated?: boolean
  packages?: string[]
  delete_after?: SpecDeleteAfter
  auto_suspend?: boolean
  auto_hibernate?: boolean
  idle_ignore_outbound?: boolean
  live_compute_growth?: boolean
  memory_fork_profile?: string
}
type NullableFields<T> = { [P in keyof T]?: T[P] | null }
export type RestoreMachineSpec = Pick<MachineSpec, "version" | "labels" | "env" | "networks" | "isolated">
export type MachineSpecPatch = NullableFields<Omit<MachineSpec, "size" | "env" | "secrets" | "labels" | "delete_after" | "isolated" | "connections" | "agents">> & {
  size?: NullableFields<SpecSize> | null
  env?: Record<string, string | null> | null
  secrets?: Record<string, string | null> | null
  labels?: Record<string, string | null> | null
  delete_after?: { seconds?: number | null; cron?: string | null } | null
}
type SpecSettings = Pick<MachineSpec, "auto_suspend" | "auto_hibernate" | "idle_ignore_outbound" |
  "live_compute_growth" | "memory_fork_profile">

/** Builds creation Specs. Every call allocates a new builder, and build returns a detached value. */
export class MachineSpecBuilder {
  readonly #spec: MachineSpec

  constructor(initial: Partial<MachineSpec> = {}) {
    this.#spec = structuredClone({ ...initial, version: initial.version ?? 1 })
  }

  build(): MachineSpec { return structuredClone(this.#spec) }

  withBase(base: string) {
    if (this.#spec.base !== undefined && this.#spec.base !== base) {
      throw new Error("Spec base is already set")
    }
    return new MachineSpecBuilder({ ...this.#spec, base })
  }

  withSize(size: SpecSize) {
    const next = { ...this.#spec.size }
    for (const key of Object.keys(size) as (keyof SpecSize)[]) {
      const requested = size[key]
      if (requested === undefined) continue
      if (next[key] !== undefined && next[key] !== requested) {
        throw new Error(`Spec size.${key} is already set`)
      }
      next[key] = requested
    }
    return new MachineSpecBuilder({ ...this.#spec, size: next })
  }

  withEnv(env: Readonly<Record<string, string>>) {
    return new MachineSpecBuilder({ ...this.#spec, env: { ...this.#spec.env, ...env } })
  }

  withSecrets(secrets: Readonly<Record<string, string>>) {
    return new MachineSpecBuilder({ ...this.#spec, secrets: { ...this.#spec.secrets, ...secrets } })
  }

  withLabels(labels: Readonly<Record<string, string>>) {
    return new MachineSpecBuilder({ ...this.#spec, labels: { ...this.#spec.labels, ...labels } })
  }

  isolated(enabled = true) {
    return new MachineSpecBuilder({ ...this.#spec, isolated: enabled })
  }

  withConnections(connections: Readonly<Record<string, string>>) {
    return new MachineSpecBuilder({ ...this.#spec, connections: { ...this.#spec.connections, ...connections } })
  }

  withAgents(...agents: SpecAgent[]) {
    return new MachineSpecBuilder({ ...this.#spec, agents: [...new Set([...(this.#spec.agents ?? []), ...agents])] })
  }

  withNetworks(...networks: string[]) {
    return new MachineSpecBuilder({ ...this.#spec,
      networks: [...new Set([...(this.#spec.networks ?? []), ...networks].map(network => network.toLowerCase()))],
    })
  }

  withPackages(...packages: string[]) {
    return new MachineSpecBuilder({ ...this.#spec, packages: [...new Set([...(this.#spec.packages ?? []), ...packages])] })
  }

  withDeleteAfter(rule: SpecDeleteAfter) {
    return new MachineSpecBuilder({ ...this.#spec, delete_after: rule })
  }

  withSettings(settings: SpecSettings) {
    return new MachineSpecBuilder({ ...this.#spec, ...settings })
  }
}

export type SpecExpectation = { expected_revision: number; expected_hash?: string } |
  { expected_revision?: number; expected_hash: string }
export type MachineSpecPackage = {
  index: number
  command: string
  state: "pending" | "running" | "done" | "failed" | "skipped"
  attempts: number
  task_id?: string
  stdout?: string
  stderr?: string
  operation_id?: string
  selected?: boolean
  started_at?: string
  error?: string
  execution?: unknown
}
export type MachineSpecObserved = {
  power: string
  resources?: unknown
  resource_source: string
  resource_error?: string
  networks: { networks: string[]; policy_revision: number; applied_revision: number; status: string }
  lifecycle?: unknown
  environment_revision?: EnvironmentRevision
  operation?: Operation
}
export type MachineSpecView = {
  machine_id: string
  created: MachineSpec | null
  current: MachineSpec
  revision: number
  hash: string
  adopted_at?: string
  observed: MachineSpecObserved
  packages: MachineSpecPackage[] | null
  delete_at?: string
  expiry_error?: string
}
export type SpecChange = {
  path: string
  before?: unknown
  after?: unknown
  effect: "live" | "reboot_recommended" | "reboot" | "refused"
  reason: string
}
export type MachineSpecPlan = {
  machine_id: string
  revision: number
  hash: string
  next: MachineSpec
  changes: SpecChange[] | null
  applicable: boolean
}
export type MachineSpecResult = {
  status: "applied" | "pending" | "partial" | "refused" | "superseded" | "unknown"
  plan: MachineSpecPlan
  spec: MachineSpecView
  operation?: Operation
}
export type MachineLabels = {
  machine_id: string
  labels: Record<string, string>
  revision: number
  hash: string
}
export type MachineLabelPatch =
  { set?: Record<string, string>; remove?: readonly string[]; replace_all?: never } |
  { set?: never; remove?: never; replace_all: Record<string, string> }
export type LabeledMachine = Machine & { labels?: Record<string, string> }
type WithSpec = Pick<CreateMachine, "name" | "start" | "placement" | "boot_mode" | "runtime_instance_id" | "network" | "isolated">

export const machineSpecPath = (id: string) => `machines/${encodeURIComponent(id)}/spec`
const labelPath = (id: string) => `machines/${encodeURIComponent(id)}/labels`

export function machineLabelQuery(selectors: readonly string[]) {
  const query = new URLSearchParams()
  for (const selector of selectors) query.append("label", selector)
  return selectors.length ? "machines?" + query.toString() : "machines"
}

export class MachineSpecsResource {
  constructor(private readonly client: Client) {}

  get(id: string, signal?: AbortSignal) {
    return this.client.get<MachineSpecView>(machineSpecPath(id), signal)
  }

  create(machine: WithSpec, spec: MachineSpec | MachineSpecBuilder, options?: WriteOptions) {
    return this.client.mutate<Operation>("machines", { ...machine, spec: spec instanceof MachineSpecBuilder ? spec.build() : spec },
      { ...options, method: "POST" })
  }

  async plan(id: string, patch: MachineSpecPatch, expected?: SpecExpectation, signal?: AbortSignal): Promise<MachineSpecPlan> {
    const response = await this.client.response(machineSpecPath(id) + "/plan", {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ patch, ...expected }), signal,
    })
    return response.json()
  }

  apply(id: string, patch: MachineSpecPatch, expected: SpecExpectation, options?: WriteOptions) {
    return this.client.mutate<MachineSpecResult>(machineSpecPath(id), { patch, ...expected }, { ...options, method: "PATCH" })
  }

  /**
   * Recheck the current Spec and retry revision conflicts, with at most three attempts.
   * The transform can run more than once. Keep it free of external writes and other side effects.
   */
  async update(id: string, transform: (current: MachineSpec) => MachineSpecPatch, options?: Pick<WriteOptions, "signal">) {
    for (let attempt = 1; ; attempt++) {
      const current = await this.get(id, options?.signal)
      const patch = transform(current.current)
      try {
        return await this.apply(id, patch, { expected_revision: current.revision }, options)
      } catch (error) {
        if (attempt === 3 || !(error instanceof PlatformError) || error.code !== "REVISION_CONFLICT") throw error
      }
    }
  }

  async validateYAML(yaml: string, mode: "spec", signal?: AbortSignal): Promise<MachineSpec>
  async validateYAML(yaml: string, mode: "patch", signal?: AbortSignal): Promise<MachineSpecPatch>
  async validateYAML(yaml: string, mode: "spec" | "patch", signal?: AbortSignal): Promise<MachineSpec | MachineSpecPatch> {
    const response = await this.client.response("machine-spec/yaml?" + new URLSearchParams({ mode }), {
      method: "POST", headers: { "Content-Type": "application/yaml" }, body: yaml, signal,
    })
    return response.json()
  }

  exportYAML(id: string, view: "current" | "created" = "current", signal?: AbortSignal) {
    return this.client.response(machineSpecPath(id) + "/yaml?" + new URLSearchParams({ view }), { signal })
  }

  retryPackage(id: string, index: number, options?: WriteOptions) {
    return this.client.mutate<{ state: "pending" }>(machineSpecPath(id) + "/packages/retry", { index }, { ...options, method: "POST" })
  }

  getLabels(id: string, signal?: AbortSignal) {
    return this.client.get<MachineLabels>(labelPath(id), signal)
  }

  updateLabels(id: string, labels: MachineLabelPatch, expected: SpecExpectation, options?: WriteOptions) {
    return this.client.mutate<MachineLabels>(labelPath(id), { ...labels, ...expected }, { ...options, method: "PATCH" })
  }

  listByLabels(selectors: readonly string[], { limit = 100, signal }: Omit<PageOptions, "cursor"> = {}) {
    return this.client.pages<LabeledMachine>(machineLabelQuery(selectors), limit, signal)
  }

  listPageByLabels(selectors: readonly string[], options?: PageOptions) {
    return this.client.page<LabeledMachine>(machineLabelQuery(selectors), options)
  }
}
