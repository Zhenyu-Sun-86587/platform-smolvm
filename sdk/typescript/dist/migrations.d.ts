import type { EnvironmentRevision } from "./environment.js";
import type { Client, ErrorDetail, Operation, OperationState, WriteOptions } from "./index.js";
export interface MigrationRequest {
    target_worker_id: string;
    mode?: "cold" | "live";
}
export interface MigrationBootEnvironmentProof {
    revision: EnvironmentRevision;
    execution: {
        instance_id: string;
        incarnation_id: string;
        execution_epoch: number;
    };
}
export interface MigrationStatus {
    migration_id: string;
    machine_id: string;
    mode: NonNullable<MigrationRequest["mode"]>;
    source_worker_id: string;
    target_worker_id: string;
    expected_owner_epoch: number;
    target_owner_epoch: number;
    phase: "preparing" | "source_fenced" | "committed" | "activating" | "completed" | "aborting" | "aborted";
    state: OperationState;
    decision: "pending" | "source" | "target";
    cancel_requested: boolean;
    capture_id?: string;
    manifest_digest?: string;
    pause_ms?: number;
    connections: "reconnect" | "isolated";
    /** Present only after the target Guest acknowledges applying the boot environment. */
    boot_environment?: MigrationBootEnvironmentProof;
    error?: ErrorDetail | null;
}
export declare class MigrationsResource {
    private readonly client;
    constructor(client: Client);
    start(id: string, request: MigrationRequest, options?: WriteOptions): Promise<Operation>;
    get(id: string, migrationId: string, signal?: AbortSignal): Promise<MigrationStatus>;
    cancel(migrationId: string, options?: WriteOptions): Promise<Operation>;
    reconcile(migrationId: string, options?: WriteOptions): Promise<Operation>;
}
