import type { Client, MachineWriteOptions, Operation, WriteOptions } from "./index.js";
export type MachineBackupScheduleSpec = ({
    interval_seconds: number;
    cron?: never;
} | {
    cron: string;
    interval_seconds?: never;
}) & {
    retention_seconds: number;
};
export type MachineBackupSchedule = {
    enabled: boolean;
    revision: number;
    interval_seconds?: number;
    cron?: string;
    retention_seconds: number;
    next_at?: string;
};
export interface MachineBackup {
    backup_id: string;
    machine_id: string;
    operation_id: string;
    kind: "statepoint" | "disk";
    state: "queued" | "dispatching" | "observing" | "recovery_required" | "ready" | "failed" | "cancelled" | "deleting" | "deleted";
    trigger: "manual" | "schedule";
    includes_ram: boolean;
    disks?: {
        device_id: string;
        role: string;
        volume_id: string;
        generation_id: string;
        read_only: boolean;
        capacity_bytes: number;
    }[];
    created_at: string;
    finished_at?: string;
    revision: number;
    snapshot_id?: string;
    delete_operation_id?: string;
    failure?: {
        code?: string;
        message?: string;
    };
}
export interface DiskBackupWriter {
    device_id: string;
    role: string;
    volume_id?: string;
    generation_id: string;
    read_only: boolean;
    capacity_bytes: number;
    writable_head_id?: string;
}
export interface BucketStorageStatus {
    backend: "file" | "bucket";
    status: string;
    bucket_supported: boolean;
    attempt_id?: string;
    closure_digest?: string;
    durability: string;
    last_remote_commit?: string;
    remote_ref?: {
        closure_digest: string;
        bundle_digest: string;
        reader_id: string;
        disk_generations: string[];
    };
    unsynced: boolean;
}
export declare class MachineBackupsResource {
    private readonly client;
    constructor(client: Client);
    list(id: string, signal?: AbortSignal): AsyncGenerator<MachineBackup, any, any>;
    get(id: string, backup: string, signal?: AbortSignal): Promise<MachineBackup>;
    scheduleGet(id: string, signal?: AbortSignal): Promise<MachineBackupSchedule>;
    scheduleSet(id: string, schedule: MachineBackupScheduleSpec, options?: WriteOptions): Promise<MachineBackupSchedule>;
    scheduleClear(id: string, options?: WriteOptions): Promise<MachineBackupSchedule>;
    trigger(id: string, options?: MachineWriteOptions & {
        kind?: MachineBackup["kind"];
    }): Promise<Operation>;
    delete(id: string, backup: string, options?: WriteOptions): Promise<Operation>;
    restore(id: string, backup: string, options: MachineWriteOptions & {
        confirm: true;
    }): Promise<Operation>;
}
export declare class MachineStorageResource {
    private readonly client;
    constructor(client: Client);
    get(id: string, signal?: AbortSignal): Promise<BucketStorageStatus>;
    configure(id: string, body: {
        backend: BucketStorageStatus["backend"];
    } | {
        sync: true;
    }, options?: MachineWriteOptions): Promise<Operation>;
}
