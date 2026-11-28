import type { Client, CreateMachine, ForkBatch, GuestFileEntry, GuestFileUpload, Machine, MachineWriteOptions, MemoryForkBackend, Operation, Page, Task, TaskSpec, WriteOptions } from "./index.js";
import type { WaitOptions } from "./streaming.js";
import { MachineSpecsResource } from "./machine-spec.js";
import type { GuestSelfDeleteIntent } from "./guest-self-delete.js";
export interface PageOptions {
    cursor?: string;
    limit?: number;
    signal?: AbortSignal;
}
export type PowerAction = "start" | "stop" | "pause" | "resume" | "wake" | "standby" | "hibernate";
export declare class MachinesResource {
    private readonly client;
    readonly spec: MachineSpecsResource;
    constructor(client: Client);
    get files(): FilesResource;
    get fs(): import("./files.js").FileSystemResource;
    get backups(): import("./machine-storage.js").MachineBackupsResource;
    get storage(): import("./machine-storage.js").MachineStorageResource;
    get tasks(): TasksResource;
    get execs(): ExecsResource;
    get agents(): import("./agent-sessions.js").AgentSessionsResource;
    create(spec: CreateMachine, options?: WriteOptions): Promise<Operation>;
    get(id: string, signal?: AbortSignal): Promise<Machine>;
    list(signal?: AbortSignal): AsyncGenerator<Machine, any, any>;
    listPage(options?: PageOptions): Promise<Page<Machine>>;
    power(id: string, action: PowerAction, options?: MachineWriteOptions): Promise<Operation>;
    delete(id: string, options?: MachineWriteOptions): Promise<Operation>;
    fork(id: string, name: string, options?: MachineWriteOptions & {
        requireIndependent?: boolean;
        memoryForkBackend?: MemoryForkBackend;
    }): Promise<Operation>;
    forkBatch(id: string, spec: ForkBatch, options?: MachineWriteOptions): Promise<Operation>;
}
export declare class OperationsResource {
    private readonly client;
    constructor(client: Client);
    get(id: string, signal?: AbortSignal): Promise<Operation>;
    guestSelfDelete(receipt: GuestSelfDeleteIntent, signal?: AbortSignal): Promise<Operation>;
    list(signal?: AbortSignal): AsyncGenerator<Operation, any, any>;
    listPage(options?: PageOptions): Promise<Page<Operation>>;
    wait(id: string, options?: WaitOptions<Operation>): Promise<Operation>;
    waitSuccess(id: string, options?: WaitOptions<Operation>): Promise<Operation>;
    cancel(id: string, options?: WriteOptions): Promise<Operation>;
}
export interface TaskOutputOptions {
    stream?: "stdout" | "stderr";
    offset?: number;
    limit?: number;
    signal?: AbortSignal;
}
export interface TaskOutput {
    start: number;
    end: number;
    next: number;
    gap: boolean;
    complete: boolean;
    dropped: number;
    bytes: Uint8Array;
}
export declare class TasksResource {
    private readonly client;
    constructor(client: Client);
    start(id: string, spec: TaskSpec, options?: MachineWriteOptions): Promise<Operation>;
    get(id: string, signal?: AbortSignal): Promise<Task>;
    list(id: string, signal?: AbortSignal): AsyncGenerator<Task, any, any>;
    listPage(id: string, options?: PageOptions): Promise<Page<Task>>;
    wait(id: string, options?: WaitOptions<Task>): Promise<Task>;
    cancel(id: string, graceSeconds?: number, options?: WriteOptions): Promise<Operation>;
    readOutput(id: string, { stream, offset, limit, signal }?: TaskOutputOptions): Promise<{
        bytes: Uint8Array<ArrayBuffer>;
        end: number;
        start: number;
        gap: boolean;
        complete: boolean;
        next: number;
        dropped: number;
    }>;
    output(id: string, options?: TaskOutputOptions): AsyncGenerator<TaskOutput>;
}
export interface ExecSpec {
    argv: string[];
    cwd?: string;
    user?: string;
    env?: Record<string, string>;
    tty?: boolean;
    interactive?: boolean;
    cols?: number;
    rows?: number;
    wait_seconds?: number;
    timeout_seconds?: number;
}
export interface ExecFrame {
    stream: "stdout" | "stderr" | "pty";
    offset: number;
    data: string;
}
export interface ExecSession {
    exec_id: string;
    machine_id: string;
    state: string;
    error?: string;
    exit_code?: number | null;
    output: ExecFrame[];
    next: number;
    retained_from: number;
    end: number;
    gap?: {
        from: number;
        to: number;
    };
    stdin_seq: number;
    done: boolean;
    environment_revision?: unknown;
}
export interface ExecListItem {
    exec_id: string;
    machine_id: string;
    state: string;
    exit_code?: number | null;
    environment_revision?: unknown;
}
export type ExecOutput = Omit<ExecSession, "output"> & {
    output: (Omit<ExecFrame, "data"> & {
        bytes: Uint8Array;
    })[];
};
export interface ExecOutputOptions {
    cursor?: number;
    limit?: number;
    signal?: AbortSignal;
}
export declare class ExecsResource {
    private readonly client;
    constructor(client: Client);
    start(id: string, spec: ExecSpec, options?: WriteOptions): Promise<ExecSession>;
    get(id: string, signal?: AbortSignal): Promise<ExecSession>;
    list(id: string, signal?: AbortSignal): AsyncGenerator<ExecListItem, any, any>;
    listPage(id: string, options?: PageOptions): Promise<Page<ExecListItem>>;
    wait(id: string, options?: WaitOptions<ExecSession>): Promise<ExecSession>;
    terminate(id: string, signal?: AbortSignal): Promise<ExecSession>;
    readOutput(id: string, { cursor, limit, signal }?: ExecOutputOptions): Promise<ExecOutput>;
    output(id: string, options?: ExecOutputOptions): AsyncGenerator<ExecOutput>;
    attach(id: string, signal?: AbortSignal): Promise<WebSocket>;
}
export declare const maxUploadBytes: number;
export interface FileReadOptions {
    offset?: number;
    length?: number;
    signal?: AbortSignal;
}
export interface FileRead {
    offset: number;
    nextOffset: number;
    complete: boolean;
    bytes: Uint8Array;
    source: "http-range" | "live-stream";
}
export type FileUploadOptions = Omit<WriteOptions, "method">;
export declare class FilesResource {
    private readonly client;
    constructor(client: Client);
    get v2(): import("./files.js").FileSystemResource;
    list(id: string, path?: string, signal?: AbortSignal): AsyncGenerator<GuestFileEntry, any, any>;
    listPage(id: string, path?: string, options?: PageOptions): Promise<Page<GuestFileEntry>>;
    download(id: string, path: string, signal?: AbortSignal): Promise<Response>;
    upload(id: string, path: string, data: Blob | ReadableStream<Uint8Array>, options?: FileUploadOptions): Promise<GuestFileUpload>;
    read(id: string, path: string, { offset, length, signal }?: FileReadOptions): Promise<FileRead>;
}
