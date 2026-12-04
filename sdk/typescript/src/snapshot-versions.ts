import type { CaptureMode, Client, MachineWriteOptions, Snapshot, VolumeRestorePolicy, WriteOptions } from "./index.js"
import { MachineSpecBuilder } from "./machine-spec.js"
import type { RestoreMachineSpec } from "./machine-spec.js"

export type SnapshotRestoreOptions = WriteOptions & {
  volumeRestorePolicy?: VolumeRestorePolicy
  managedAutomations?: boolean
  isolated?: boolean
  spec?: RestoreMachineSpec | MachineSpecBuilder
}

export interface SnapshotVersion {
  name: string
  version: string
  current: boolean
  alias_revision: number
  publication: "published" | "staged" | "revision_conflict"
}
export interface SnapshotVersions {
  name: string
  current_snapshot_id?: string
  alias_revision: number
  items: SnapshotRecord[]
}
export interface SnapshotPromotion {
  name: string
  current_snapshot_id: string
  alias_revision: number
  changed: boolean
}
export interface SnapshotTransfer {
  transfer_attempt_id: string
  snapshot_id: string
  snapshot_revision: number
  direction: "archive" | "unarchive"
  state: "queued" | "running" | "cancelling" | "aborting" | "committed" | "succeeded" | "failed" | "cancelled"
  attempt: number
  bytes_transferred: number
  error_code?: string
  updated_at: string
}
export interface SnapshotStorage {
  snapshot_version?: SnapshotVersion
  residency?: "local" | "remote" | "both"
  closure_digest?: string
  bundle_digest?: string
  reader_id?: string
  disk_generations?: string[]
  remote_committed_at?: string
  transfer_attempt_id?: string
}

export type SnapshotRecord = Snapshot & SnapshotStorage

export class SnapshotVersionsResource {
  constructor(private readonly client: Client) {}

  list(machineId?: string, signal?: AbortSignal) {
    return this.client.pages<SnapshotRecord>(machineId ? "machines/" + encodeURIComponent(machineId) + "/snapshots" : "snapshots",
      100, signal)
  }

  get(id: string, signal?: AbortSignal) {
    return this.client.get<SnapshotRecord>("snapshots/" + encodeURIComponent(id), signal)
  }

  async delete(id: string, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.get(id, options.signal)).revision
    return this.client.mutate("snapshots/" + encodeURIComponent(id), {}, { ...options, method: "DELETE", revision })
  }

  versions(name: string, signal?: AbortSignal) {
    return this.client.get<SnapshotVersions>("snapshot-names/" + encodeURIComponent(name) + "/versions", signal)
  }

  async setCurrentVersion(name: string, version: string, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.versions(name, options.signal)).alias_revision
    return this.client.mutate<SnapshotPromotion>("snapshot-names/" + encodeURIComponent(name) + "/current",
      { snapshot_version: version }, { ...options, revision })
  }

  async create(id: string, name: string, {
    staged, captureMode = "vm", purpose = "clone", label, aliasRevision, managedAutomations, ...options
  }: MachineWriteOptions & {
    staged?: boolean
    captureMode?: CaptureMode
    purpose?: "clone" | "recovery"
    label?: string
    aliasRevision?: number
    managedAutomations?: boolean
  } = {}) {
    const machine = options.revision === undefined || options.generation === undefined
      ? await this.client.getMachine(id, options.signal) : undefined
    return this.client.mutate("machines/" + encodeURIComponent(id) + "/snapshots", {
      name, staged, capture_mode: captureMode, purpose, label, expected_alias_revision: aliasRevision,
      managed_automations: managedAutomations,
      expected_generation: options.generation ?? machine?.binding_generation,
    }, { ...options, revision: options.revision ?? machine?.revision })
  }

  restore(from: string, name: string, { volumeRestorePolicy, managedAutomations, isolated, spec, ...options }: SnapshotRestoreOptions = {}) {
    return this.client.mutate("restores", { from_snapshot: from, name, volume_restore_policy: volumeRestorePolicy,
      managed_automations: managedAutomations, isolated, spec: spec instanceof MachineSpecBuilder ? spec.build() : spec }, options)
  }

  capture: Client["capture"] = (...args) => this.client.capture(...args)
  checkpoint: Client["checkpoint"] = (...args) => this.client.checkpoint(...args)

  archive(id: string, options?: WriteOptions) { return this.transferSnapshot(id, "archive", options) }
  unarchive(id: string, options?: WriteOptions) { return this.transferSnapshot(id, "unarchive", options) }

  private async transferSnapshot(id: string, direction: "archive" | "unarchive", options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.client.getSnapshot(id, options.signal)).revision
    return this.client.mutate("snapshots/" + encodeURIComponent(id) + "/" + direction, {}, { ...options, revision })
  }

  transfer(operationId: string, signal?: AbortSignal) {
    return this.client.get<SnapshotTransfer>("operations/" + encodeURIComponent(operationId) + "/snapshot-transfer", signal)
  }
}
