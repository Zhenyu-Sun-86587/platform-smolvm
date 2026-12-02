import type { EnvironmentRevision } from "./environment.js"
import { machine } from "./index.js"
import type { Client, ErrorDetail, Operation, OperationState, WriteOptions } from "./index.js"

export interface MigrationRequest {
  target_worker_id: string
  mode?: "cold" | "live"
}

export interface MigrationBootEnvironmentProof {
  revision: EnvironmentRevision
  execution: {
    instance_id: string
    incarnation_id: string
    execution_epoch: number
  }
}

export interface MigrationMilestones {
  owner_committed?: number
  activated?: number
  guest_ready?: number
  network_ready?: number
  cleanup_pending?: number
  source_finalized?: number
  backup_released?: number
  completed?: number
}

export interface MigrationPrecopyRound {
  round: number
  manual_protect?: boolean
  dirty_pages?: number
  wire_chunks?: number
  wire_bytes?: number
  round_ms?: number
}

export interface MigrationPrecopySummary {
  attempted: boolean
  completed: boolean
  stop_reason?: string
  fallback_reason?: string
  total_wire_bytes?: number
  total_ms?: number
  rounds?: MigrationPrecopyRound[]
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
  decision: "pending" | "source" | "target"
  cancel_requested: boolean
  capture_id?: string
  manifest_digest?: string
  pause_ms?: number
  target_available?: boolean
  target_available_ms?: number
  cleanup_completed_ms?: number
  cleanup_error?: ErrorDetail | null
  milestones?: MigrationMilestones
  precopy?: MigrationPrecopySummary
  connections: "reconnect" | "isolated"
  /** Present only after the target Guest acknowledges applying the boot environment. */
  boot_environment?: MigrationBootEnvironmentProof
  error?: ErrorDetail | null
}

export class MigrationsResource {
  constructor(private readonly client: Client) {}

  async start(id: string, request: MigrationRequest, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.client.getMachine(id, options.signal)).revision
    return this.client.mutate<Operation>(machine(id) + "/migrations", { ...request, mode: request.mode ?? "cold" },
      { ...options, method: "POST", revision })
  }

  get(id: string, migrationId: string, signal?: AbortSignal) {
    return this.client.get<MigrationStatus>(machine(id) + "/migrations/" + encodeURIComponent(migrationId), signal)
  }

  cancel(migrationId: string, options?: WriteOptions) {
    return this.client.operations.cancel(migrationId, options)
  }

  reconcile(migrationId: string, options?: WriteOptions) {
    return this.client.operations.reconcile(migrationId, options)
  }
}
