import type { Client, MachineWriteOptions, PageOptions, TaskOutput, TaskOutputOptions, WriteOptions } from "./index.js";
import type { EnvironmentRevision } from "./environment.js";
import type { WaitOptions } from "./streaming.js";
export interface AutomationRunRequest {
    entry_path: string;
    args?: string[];
    request_id?: string;
}
export interface AutomationRun {
    id: string;
    machine_id: string;
    entry_path: string;
    state: string;
    operation_id: string;
    job_id?: string;
    task_id?: string;
    exit_code?: number;
    error?: string;
    generation?: number;
    source_hash?: string;
    source_device_id?: string;
    source_binding?: "bound" | "unbound";
    bindings?: AutomationBinding[];
}
export interface AutomationBinding {
    toolkit: string;
    alias?: string;
    connection_id?: string;
    authorization_url?: string;
}
export interface AutomationJob {
    id: string;
    machine_id: string;
    entry_path: string;
    generation: number;
    state: string;
    source_hash?: string;
    source_device_id?: string;
    source_binding?: "bound" | "unbound";
    env_revision?: EnvironmentRevision;
    bindings: AutomationBinding[] | null;
    registrations: {
        id: string;
        kind: string;
        spec?: string;
        toolkit?: string;
        alias?: string;
        slug?: string;
        schema_hash?: string;
        config?: unknown;
        provider_id?: string;
        next_at?: string;
    }[] | null;
    attempt: number;
    next_attempt_at?: string;
    last_run_at?: string;
    task_id?: string;
    error?: string;
    name?: string;
}
export interface AutomationDelivery {
    id: string;
    event_id: string;
    provider_log_id: string;
    generation: number;
    state: string;
    reason: string;
    received_at: string;
    updated_at: string;
}
export interface AutomationLogOptions extends TaskOutputOptions {
    generation?: number;
    taskId?: string;
}
export interface AutomationLogPage extends Omit<TaskOutput, "dropped"> {
    generation: number;
    task_id: string;
    dropped?: number;
}
export interface AutomationDescription {
    state: string;
    source_hash: string;
    truncated?: boolean;
    reason?: string;
    name?: string;
    document?: {
        name: string;
        summary: string;
        trigger_explanation: string;
        overview: string;
        behaviour: string;
        notes: string;
        nodes: {
            id: string;
            label: string;
            description: string;
        }[];
        edges: {
            from: string;
            to: string;
        }[];
    };
}
export declare class AutomationsResource {
    private readonly client;
    constructor(client: Client);
    start(id: string, spec: AutomationRunRequest, options?: MachineWriteOptions): Promise<AutomationRun>;
    byRequest(machineId: string, requestId: string, signal?: AbortSignal): Promise<AutomationRun>;
    getRun(id: string, signal?: AbortSignal): Promise<AutomationRun>;
    run(id: string, signal?: AbortSignal): Promise<AutomationRun>;
    waitRun(id: string, options?: WaitOptions<AutomationRun>): Promise<AutomationRun>;
    list(machineId?: string, signal?: AbortSignal): AsyncGenerator<AutomationJob, any, any>;
    listPage(machineId?: string, options?: PageOptions): Promise<import("./index.js").Page<AutomationJob>>;
    get(id: string, signal?: AbortSignal): Promise<AutomationJob>;
    deliveries(id: string, signal?: AbortSignal): Promise<AutomationDelivery[]>;
    restart(id: string, options?: WriteOptions): Promise<AutomationRun>;
    stop(id: string, options?: WriteOptions): Promise<AutomationJob>;
    remove(id: string, options?: WriteOptions): Promise<AutomationJob>;
    description(id: string, signal?: AbortSignal): Promise<AutomationDescription>;
    descriptions(ids: readonly string[], signal?: AbortSignal): Promise<Record<string, {
        name?: string;
        summary?: string;
    }>>;
    rename(id: string, name: string, options?: WriteOptions): Promise<{
        name: string;
    }>;
    runLogs(id: string, options?: AutomationLogOptions): Promise<AutomationLogPage>;
    jobLogs(id: string, options?: AutomationLogOptions): Promise<AutomationLogPage>;
    private jobsPath;
    private logs;
}
