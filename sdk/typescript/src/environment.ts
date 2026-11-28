import { machine } from "./index.js"
import type { Client, WriteOptions } from "./index.js"

export type EnvironmentKind = "env" | "secret"
export type EnvironmentScope = "global" | "unattached"
export interface EnvironmentRevision { catalog: number; machine: number }

export interface EnvironmentReference {
  kind: EnvironmentKind
  name: string
  scope: EnvironmentScope
}

type HostBoundOptions = { domains?: string[]; replace_in?: string[] }

export interface EnvironmentEntry extends EnvironmentReference, HostBoundOptions {
  value?: string
  secret_ref?: string
  version: number
  status: string
  updated_at: string
}

interface HostBoundDelivery {
  host_bound_delivery?: "applied" | "pending"
  host_bound_delivery_error?: string
}

export interface EnvironmentCatalog extends HostBoundDelivery {
  revision: number
  items: EnvironmentEntry[]
}

export interface EnvironmentChange extends EnvironmentReference, HostBoundDelivery {
  revision: number
  from_scope?: EnvironmentScope
  version: number
  updated_machine_bindings?: number
  status: string
}

export interface MachineEnvironmentSpec {
  env?: Record<string, string>
  bindings?: Record<string, EnvironmentReference>
}

export interface MachineEnvironment extends HostBoundDelivery {
  machine_id: string
  revision: EnvironmentRevision
  configuration: MachineEnvironmentSpec & { revision: number }
  effective: (EnvironmentReference & { variable: string; status: string; version?: number; delivery?: string })[]
  applies_to: string
  consumers: string[]
}

export interface HostBoundTrust {
  status: "unavailable" | "not_configured" | "execution_required" | "trust_required" | "installed"
  machine_revision: number
  reason_code?: string
  execution_epoch?: number
  ca_sha256?: string
}

export interface HostBoundTrustReceipt {
  status: "installed"
  execution_epoch: number
  ca_sha256: string
}

const machineEnvironment = (id: string) => machine(id) + "/environment"

export class EnvironmentResource {
  constructor(private readonly client: Client) {}

  catalog(signal?: AbortSignal) { return this.client.get<EnvironmentCatalog>("environment", signal) }

  machine(id: string, signal?: AbortSignal) {
    return this.client.get<MachineEnvironment>(machineEnvironment(id), signal)
  }

  configure(id: string, spec: MachineEnvironmentSpec, options: WriteOptions & { revision: number }) {
    return this.client.mutate<MachineEnvironment>(machineEnvironment(id), spec, { ...options, method: "PUT" })
  }

  hostBoundTrust(id: string, signal?: AbortSignal) {
    return this.client.get<HostBoundTrust>(machineEnvironment(id) + "/host-bound-trust", signal)
  }

  installHostBoundTrust(id: string, executionEpoch: number, options: WriteOptions & { revision: number }) {
    return this.client.mutate<HostBoundTrustReceipt>(machineEnvironment(id) + "/host-bound-trust",
      { install_ca: true, expected_execution_epoch: executionEpoch }, { ...options, method: "POST" })
  }
}

type EntryOptions = WriteOptions & { revision: number; version?: number }
type SetEntryOptions<K extends EnvironmentKind> = EntryOptions &
  (K extends "secret" ? HostBoundOptions & { preserve_host_bound?: boolean } : Record<never, never>)

export class EnvironmentEntriesResource<K extends EnvironmentKind> {
  constructor(private readonly client: Client, private readonly kind: K) {}

  async list(signal?: AbortSignal) {
    const catalog = await this.client.environment.catalog(signal)
    return { ...catalog, items: catalog.items.filter(item => item.kind === this.kind) }
  }

  set(scope: EnvironmentScope, name: string, value: string, options: SetEntryOptions<K>) {
    const { version, intent, revision, signal, method: _, ...hostBound } = options
    return this.client.mutate<EnvironmentChange>(this.path(scope, name), { ...hostBound, value, version },
      { intent, revision, signal, method: "PUT" })
  }

  remove(scope: EnvironmentScope, name: string, { version, ...options }: EntryOptions) {
    return this.client.mutate<EnvironmentChange>(this.path(scope, name), { version }, { ...options, method: "DELETE" })
  }

  move(scope: EnvironmentScope, name: string, target: EnvironmentScope, { version, ...options }: EntryOptions) {
    return this.client.mutate<EnvironmentChange>(this.path(scope, name) + "/move", { scope: target, version },
      { ...options, method: "POST" })
  }

  private path(scope: EnvironmentScope, name: string) {
    return "environment/" + this.kind + "/" + encodeURIComponent(scope) + "/" + encodeURIComponent(name)
  }
}
