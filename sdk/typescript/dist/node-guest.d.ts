import { Client } from "./index.js";
import type { MachineWriteOptions, Mutation, Operation, Task, TaskSpec, WriteOptions } from "./index.js";
import { NodeGuestLocalBridgeResource } from "./node-local-browser.js";
export type { LocalBrowserConnector, LocalBrowserOptions, LocalCDPBrowser } from "./node-local-browser.js";
import type { GuestSelfDeleteIntent } from "./guest-self-delete.js";
import { type ClientOptions, type Fetcher } from "./transport.js";
export interface GuestClientOptions extends Omit<ClientOptions, "fetch"> {
    port?: number;
    connectTimeoutMs?: number;
    python?: string;
    /** Trusted attested relay transport. Default uses Linux AF_VSOCK through Python 3.10+. */
    wire?: Fetcher;
}
export interface GuestIdentity {
    version: number;
    machine_id: string;
    worker_id: string;
    binding_id: string;
    binding_generation: number;
    incarnation_id: string;
    execution_epoch: number;
    expires_at: string;
    actions: string[];
}
export interface GuestExecSpec {
    command: string[];
    cwd?: string;
    env?: Record<string, string>;
    stdin?: string;
    timeout_seconds?: number;
}
export interface GuestExecResult {
    stdout: Uint8Array;
    stderr: Uint8Array;
    exit_code: number;
}
export declare class GuestClient extends Client {
    readonly localBridge: NodeGuestLocalBridgeResource;
    constructor({ port, connectTimeoutMs, python, wire, ...options }?: GuestClientOptions);
    identity(signal?: AbortSignal): Promise<GuestIdentity>;
    /** Prepare an intent that management can use even if the Guest exits before its reply. */
    prepareSelfDelete({ intent, signal }?: Pick<WriteOptions, "intent" | "signal">): Promise<GuestSelfDeleteIntent>;
    /** Submit once and return the accepted Operation without waiting inside the Guest. */
    deleteSelf({ confirm, receipt, signal }: {
        confirm: boolean;
        receipt: GuestSelfDeleteIntent;
        signal?: AbortSignal;
    }): Promise<Operation>;
    create(name: string, options?: WriteOptions): Promise<Operation>;
    startGuestTask(id: string, spec: TaskSpec, options?: MachineWriteOptions): Promise<Operation>;
    guestExec(id: string, spec: GuestExecSpec, signal?: AbortSignal): Promise<GuestExecResult>;
    guestTask(id: string, taskId: string, signal?: AbortSignal): Promise<Task>;
    guestTaskOutput(id: string, taskId: string, options?: import("./resources.js").TaskOutputOptions): Promise<{
        bytes: Uint8Array<ArrayBuffer>;
        end: number;
        start: number;
        gap: boolean;
        complete: boolean;
        next: number;
        dropped: number;
    }>;
    cancelGuestTask(machineId: string, taskId: string, graceSeconds?: number, options?: WriteOptions): Promise<Operation>;
    recoverOperation(method: string, path: string, intent: Mutation, signal?: AbortSignal): Promise<Operation>;
}
