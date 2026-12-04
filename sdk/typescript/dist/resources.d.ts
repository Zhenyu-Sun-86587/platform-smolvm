import type { Client, CreateMachine, ForkBatch, GuestFileEntry, GuestFileUpload, Machine, MachineWriteOptions, Operation, Page, ResourcePatch, Task, TaskSpec, WriteOptions } from "./index.js";
import type { WaitOptions } from "./streaming.js";
import { MachineSpecsResource } from "./machine-spec.js";
import type { SpecDeleteAfter, SpecExpectation } from "./machine-spec.js";
import type { GuestSelfDeleteIntent } from "./guest-self-delete.js";
export interface PageOptions {
    cursor?: string;
    limit?: number;
    signal?: AbortSignal;
}
export interface MachineListOptions extends Omit<PageOptions, "cursor"> {
    /** Match every selector. Use "env=preview" for equality or "gpu" for key existence. */
    labels?: readonly string[];
}
export type PowerAction = "start" | "stop" | "reboot" | "pause" | "resume" | "wake" | "standby" | "hibernate";
export interface MachineConsoleCursor {
    incarnation?: string;
    after?: number;
}
export interface MachineConsoleOptions extends MachineConsoleCursor {
    follow?: boolean;
    signal?: AbortSignal;
}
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
    get automations(): import("./automations.js").AutomationsResource;
    get computer(): import("./computer.js").ComputerResource;
    get ingress(): import("./machine-ingress.js").MachineIngressResource;
    get ports(): import("./machine-ingress.js").PortsResource;
    get proxies(): import("./networks.js").ProxiesResource;
    get domains(): import("./machine-ingress.js").DomainsResource;
    get networks(): import("./networks.js").NetworksResource;
    get migrations(): import("./migrations.js").MigrationsResource;
    get checkpoints(): import("./snapshot-versions.js").SnapshotVersionsResource;
    suggestName(existingNames?: Iterable<string>): string;
    usage(id: string, signal?: AbortSignal): Promise<import("./index.js").MachineMetrics>;
    resources(id: string, signal?: AbortSignal): Promise<import("./index.js").MachineResourceStatus>;
    getEgressAllow(id: string, signal?: AbortSignal): Promise<import("./networks.js").MachineEgressAllowlist>;
    setEgressAllow(id: string, entries: readonly string[], options?: WriteOptions): Promise<Operation>;
    resize(id: string, patch: ResourcePatch, options?: MachineWriteOptions): Promise<Operation>;
    rename(id: string, name: string, options?: MachineWriteOptions): Promise<Operation>;
    clone(id: string, childName: string, options?: MachineWriteOptions): Promise<Operation>;
    waitReady(id: string, options?: WaitOptions<Machine>): Promise<Machine>;
    /** Wait for the platform to verify Exec on the current boot. */
    waitExecReady(id: string, options?: WaitOptions<Machine>): Promise<Machine>;
    /** Wait for the platform to verify SSH on the current boot. */
    waitSSHReady(id: string, options?: WaitOptions<Machine>): Promise<Machine>;
    /** Wait until the server verifies a capability on the current machine binding. */
    waitCapability(id: string, capability: string, options?: WaitOptions<Machine>): Promise<Machine>;
    private waitForAccess;
    lifecycle(id: string, signal?: AbortSignal): Promise<import("./index.js").LifecycleStatus>;
    setAutoSuspendTimeout(id: string, seconds: number, options?: MachineWriteOptions & {
        policyRevision?: number;
    }): Promise<Operation>;
    setAutoHibernateTimeout(id: string, seconds: number, options?: MachineWriteOptions & {
        policyRevision?: number;
    }): Promise<Operation>;
    setIdleIgnoreOutbound(id: string, enabled: boolean, options?: MachineWriteOptions & {
        policyRevision?: number;
    }): Promise<Operation>;
    setDeleteAfter(id: string, rule: SpecDeleteAfter, expected: SpecExpectation, options?: WriteOptions): Promise<import("./machine-spec.js").MachineSpecResult>;
    setSSH(id: string, enabled: boolean, options: WriteOptions & {
        revision: number;
    }): Promise<import("./machine-ingress.js").IngressSettings>;
    setBotProtection(id: string, mode: "on" | "sleep_only" | "off", options: WriteOptions & {
        revision: number;
    }): Promise<import("./machine-ingress.js").IngressSettings>;
    /** Discover the create fields for a System template. Remote Workers use platform placement. */
    systemPlacement(signal?: AbortSignal): Promise<Pick<CreateMachine, "boot_mode" | "runtime_instance_id" | "placement">>;
    logs(id: string, options?: MachineConsoleOptions): AsyncGenerator<Uint8Array>;
    suggestAvailableName(signal?: AbortSignal): Promise<string>;
    create(spec: CreateMachine, options?: WriteOptions): Promise<Operation>;
    get(id: string, signal?: AbortSignal): Promise<Machine>;
    list(options?: MachineListOptions | AbortSignal): AsyncGenerator<Machine, any, any>;
    listPage({ labels, ...options }?: MachineListOptions & Pick<PageOptions, "cursor">): Promise<Page<Machine>>;
    getLabels(id: string, signal?: AbortSignal): Promise<import("./machine-spec.js").MachineLabels>;
    addLabels(id: string, labels: Record<string, string>, expected: SpecExpectation, options?: WriteOptions): Promise<import("./machine-spec.js").MachineLabels>;
    removeLabels(id: string, keys: readonly string[], expected: SpecExpectation, options?: WriteOptions): Promise<import("./machine-spec.js").MachineLabels>;
    power(id: string, action: PowerAction, options?: MachineWriteOptions): Promise<Operation>;
    reboot(id: string, options?: MachineWriteOptions): Promise<Operation>;
    delete(id: string, options?: MachineWriteOptions): Promise<Operation>;
    fork(id: string, name: string, options?: Parameters<Client["fork"]>[2]): Promise<Operation>;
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
    reconcile(id: string, options?: WriteOptions): Promise<Operation>;
}
export interface TaskOutputOptions {
    machineId?: string;
    stream?: string;
    wait?: boolean;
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
    wait(id: string, options?: WaitOptions<Task> & {
        machineId?: string;
    }): Promise<Task>;
    cancel(id: string, graceSeconds?: number, options?: WriteOptions): Promise<Operation>;
    readOutput(id: string, { stream, offset, limit, wait, signal, machineId }?: TaskOutputOptions): Promise<{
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
    foreground?: boolean;
}
export interface ExecFrame {
    stream: "stdout" | "stderr" | "pty";
    offset: number;
    data: string;
}
export interface ExecSession {
    exec_id: string;
    environment_revision?: import("./environment.js").EnvironmentRevision;
    machine_id: string;
    state: string;
    error?: string;
    exit_code?: number | null;
    output: ExecFrame[];
    next: number;
    source_device_id?: string;
    source_binding?: "bound" | "unbound";
    retained_from: number;
    end: number;
    gap?: {
        from: number;
        to: number;
    };
    stdin_seq: number;
    done: boolean;
}
export interface ExecListItem {
    exec_id: string;
    machine_id: string;
    state: string;
    exit_code?: number | null;
}
export type ExecOutput = Omit<ExecSession, "output"> & {
    output: (Omit<ExecFrame, "data"> & {
        bytes: Uint8Array;
    })[];
};
export interface ExecOutputOptions {
    cursor?: number;
    limit?: number;
    wait?: boolean;
    signal?: AbortSignal;
}
export declare class ExecsResource {
    private readonly client;
    constructor(client: Client);
    start(id: string, spec: ExecSpec, options?: WriteOptions): Promise<ExecSession>;
    run(id: string, spec: ExecSpec, { timeoutMs, onUpdate, ...options }?: WriteOptions & WaitOptions<ExecSession>): Promise<ExecSession>;
    get(id: string, signal?: AbortSignal): Promise<ExecSession>;
    list(id: string, signal?: AbortSignal): AsyncGenerator<ExecListItem, any, any>;
    listPage(id: string, options?: PageOptions): Promise<Page<ExecListItem>>;
    wait(id: string, options?: WaitOptions<ExecSession> & {
        foreground?: boolean;
    }): Promise<ExecSession>;
    terminate(id: string, signal?: AbortSignal): Promise<ExecSession>;
    readOutput(id: string, { cursor, limit, wait, signal }?: ExecOutputOptions): Promise<ExecOutput>;
    output(id: string, options?: ExecOutputOptions): AsyncGenerator<ExecOutput>;
    attach(id: string, signal?: AbortSignal, { foreground }?: {
        foreground?: boolean | undefined;
    }): Promise<WebSocket>;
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
    mkdir: Client["fs"]["mkdir"];
    rename: Client["fs"]["rename"];
    delete: Client["fs"]["remove"];
    copy: Client["fs"]["copy"];
    get v2(): import("./files.js").FileSystemResource;
    list(id: string, path?: string, signal?: AbortSignal): AsyncGenerator<GuestFileEntry, any, any>;
    listPage(id: string, path?: string, options?: PageOptions): Promise<Page<GuestFileEntry>>;
    download(id: string, path: string, signal?: AbortSignal): Promise<Response>;
    upload(id: string, path: string, data: Blob | ReadableStream<Uint8Array>, options?: FileUploadOptions): Promise<GuestFileUpload>;
    read(id: string, path: string, { offset, length, signal }?: FileReadOptions): Promise<FileRead>;
}
