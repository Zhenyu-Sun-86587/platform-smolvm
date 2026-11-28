import type { Client, MachineWriteOptions, Operation, WriteOptions } from "./index.js"
import { machine } from "./index.js"

export type MachineBackupScheduleSpec = ({ interval_seconds: number; cron?: never } |
  { cron: string; interval_seconds?: never }) & { retention_seconds: number }

export type MachineBackupSchedule = {
  enabled: boolean
  revision: number
  interval_seconds?: number
  cron?: string
  retention_seconds: number
  next_at?: string
}

export interface MachineBackup {
  backup_id: string
  machine_id: string
  operation_id: string
  kind: "statepoint" | "disk"
  state: "queued" | "dispatching" | "observing" | "recovery_required" | "ready" | "failed" | "cancelled" | "deleting" | "deleted"
  trigger: "manual" | "schedule"
  includes_ram: boolean
  disks?: {
    device_id: string
    role: string
    volume_id: string
    generation_id: string
    read_only: boolean
    capacity_bytes: number
  }[]
  created_at: string
  finished_at?: string
  revision: number
  snapshot_id?: string
  delete_operation_id?: string
  failure?: { code?: string; message?: string }
}

export interface DiskBackupWriter {
  device_id: string
  role: string
  volume_id?: string
  generation_id: string
  read_only: boolean
  capacity_bytes: number
  writable_head_id?: string
}

export interface BucketStorageStatus {
  backend: "file" | "bucket"
  status: string
  bucket_supported: boolean
  attempt_id?: string
  closure_digest?: string
  durability: string
  last_remote_commit?: string
  remote_ref?: {
    closure_digest: string
    bundle_digest: string
    reader_id: string
    disk_generations: string[]
  }
  unsynced: boolean
}

const backupPath = (id: string) => machine(id) + "/backups"
const backupItem = (id: string, backup: string) => backupPath(id) + "/" + encodeURIComponent(backup)

async function binding(client: Client, id: string, options: MachineWriteOptions) {
  const current = options.revision === undefined || options.generation === undefined
    ? await client.getMachine(id, options.signal) : undefined
  return { revision: options.revision ?? current?.revision, expected_generation: options.generation ?? current?.binding_generation }
}

export class MachineBackupsResource {
  constructor(private readonly client: Client) {}

  list(id: string, signal?: AbortSignal) { return this.client.pages<MachineBackup>(backupPath(id), 100, signal) }
  get(id: string, backup: string, signal?: AbortSignal) { return this.client.get<MachineBackup>(backupItem(id, backup), signal) }

  scheduleGet(id: string, signal?: AbortSignal) {
    return this.client.get<MachineBackupSchedule>(backupPath(id) + "/schedule", signal)
  }

  scheduleSet(id: string, schedule: MachineBackupScheduleSpec, options?: WriteOptions) {
    return this.client.mutate<MachineBackupSchedule>(backupPath(id) + "/schedule", schedule, { ...options, method: "PUT" })
  }

  scheduleClear(id: string, options?: WriteOptions) {
    return this.client.mutate<MachineBackupSchedule>(backupPath(id) + "/schedule", {}, { ...options, method: "DELETE" })
  }

  async trigger(id: string, options: MachineWriteOptions & { kind?: MachineBackup["kind"] } = {}) {
    const { revision, expected_generation } = await binding(this.client, id, options)
    return this.client.mutate<Operation>(backupPath(id), { expected_generation, kind: options.kind }, { ...options, revision })
  }

  async delete(id: string, backup: string, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.get(id, backup, options.signal)).revision
    return this.client.mutate<Operation>(backupItem(id, backup), {}, { ...options, method: "DELETE", revision })
  }

  async restore(id: string, backup: string, options: MachineWriteOptions & { confirm: true }) {
    const { revision, expected_generation } = await binding(this.client, id, options)
    return this.client.mutate<Operation>(backupItem(id, backup) + "/restore", {
      confirm: options.confirm, expected_generation,
    }, { ...options, revision })
  }
}

export class MachineStorageResource {
  constructor(private readonly client: Client) {}

  get(id: string, signal?: AbortSignal) {
    return this.client.get<BucketStorageStatus>(machine(id) + "/storage", signal)
  }

  async configure(id: string, body: { backend: BucketStorageStatus["backend"] } | { sync: true }, options: MachineWriteOptions = {}) {
    const { revision, expected_generation } = await binding(this.client, id, options)
    return this.client.mutate<Operation>(machine(id) + "/storage", {
      ...body, expected_generation,
    }, { ...options, method: "PUT", revision })
  }
}
