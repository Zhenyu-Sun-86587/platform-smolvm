import type { CaptureMode, Client, MachineWriteOptions, Snapshot, VolumeRestorePolicy, WriteOptions } from "./index.js";
export interface SnapshotVersion {
    name: string;
    version: string;
    current: boolean;
    alias_revision: number;
    publication: "published" | "staged" | "revision_conflict";
}
export interface SnapshotVersions {
    name: string;
    current_snapshot_id?: string;
    alias_revision: number;
    items: SnapshotRecord[];
}
export interface SnapshotPromotion {
    name: string;
    current_snapshot_id: string;
    alias_revision: number;
    changed: boolean;
}
export interface SnapshotTransfer {
    transfer_attempt_id: string;
    snapshot_id: string;
    snapshot_revision: number;
    direction: "archive" | "unarchive";
    state: "queued" | "running" | "cancelling" | "aborting" | "committed" | "succeeded" | "failed" | "cancelled";
    attempt: number;
    bytes_transferred: number;
    error_code?: string;
    updated_at: string;
}
export interface SnapshotStorage {
    snapshot_version?: SnapshotVersion;
    residency?: "local" | "remote" | "both";
    closure_digest?: string;
    bundle_digest?: string;
    reader_id?: string;
    disk_generations?: string[];
    remote_committed_at?: string;
    transfer_attempt_id?: string;
}
export type SnapshotRecord = Snapshot & SnapshotStorage;
export declare class SnapshotVersionsResource {
    private readonly client;
    constructor(client: Client);
    list(machineId?: string, signal?: AbortSignal): AsyncGenerator<SnapshotRecord, any, any>;
    get(id: string, signal?: AbortSignal): Promise<SnapshotRecord>;
    delete(id: string, options?: WriteOptions): Promise<import("./index.js").Operation>;
    versions(name: string, signal?: AbortSignal): Promise<SnapshotVersions>;
    setCurrentVersion(name: string, version: string, options?: WriteOptions): Promise<SnapshotPromotion>;
    create(id: string, name: string, { staged, captureMode, purpose, label, aliasRevision, ...options }?: MachineWriteOptions & {
        staged?: boolean;
        captureMode?: CaptureMode;
        purpose?: "clone" | "recovery";
        label?: string;
        aliasRevision?: number;
    }): Promise<import("./index.js").Operation>;
    restore(from: string, name: string, { volumeRestorePolicy, ...options }?: WriteOptions & {
        volumeRestorePolicy?: VolumeRestorePolicy;
    }): Promise<import("./index.js").Operation>;
    archive(id: string, options?: WriteOptions): Promise<import("./index.js").Operation>;
    unarchive(id: string, options?: WriteOptions): Promise<import("./index.js").Operation>;
    private transferSnapshot;
    transfer(operationId: string, signal?: AbortSignal): Promise<SnapshotTransfer>;
}
