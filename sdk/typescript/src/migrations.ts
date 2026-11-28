import { machine } from "./index.js"
import type { Client, ErrorDetail, OperationState, WriteOptions } from "./index.js"

export interface MigrationRequest {
  target_worker_id: string
  mode?: "cold" | "live"
}

export interface MigrationStatus {
  migration_id: string
  machine_id: string
  mode: NonNullable<MigrationRequest["mode"]>
  source_worker_id: string
  target_worker_id: string
  expected_owner_epoch: number
  target_owner_epoch: number
  phase: "preparing" | "source_fenced" | "committed" | "activating" | "completed" | "aborting" | "aborted"
  state: OperationState
  decision: string
  cancel_requested: boolean
  capture_id?: string
  manifest_digest?: string
  pause_ms?: number
  connections: string
  error?: ErrorDetail | null
}

export class MigrationsResource {
  constructor(private readonly client: Client) {}

  async start(id: string, request: MigrationRequest, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.client.getMachine(id, options.signal)).revision
    return this.client.mutate(machine(id) + "/migrations", { ...request, mode: request.mode ?? "cold" },
      { ...options, method: "POST", revision })
  }

  get(id: string, migrationId: string, signal?: AbortSignal) {
    return this.client.get<MigrationStatus>(machine(id) + "/migrations/" + encodeURIComponent(migrationId), signal)
  }
}
