import type { Client, ErrorDetail, MachineWriteOptions, Operation, WriteOptions } from "./index.js";
import type { WaitOptions } from "./streaming.js";
export type AgentState = "starting" | "idle" | "running" | "dormant" | "closed" | "failed" | "unknown" | "not_adopted";
export type AgentFinishReason = "done" | "interrupted" | "timeout" | "max_steps" | "max_tokens" | "refused" | "failed" | "unknown";
export type AgentDelivery = "started" | "queued" | "joined" | "queued_fallback" | "unknown";
export interface AgentStart {
    harness: string;
    model?: string;
    effort?: string;
    cwd?: string;
    account_id?: string;
    guest_account?: boolean;
    instructions?: string;
    max_steps?: number;
    idle_reclaim?: boolean;
    env?: Record<string, string>;
    request_id?: string;
    fork_operation_id?: string;
    source_session_id?: string;
}
export interface AgentSession {
    session_id: string;
    request_id: string;
    operation_id?: string;
    machine_id: string;
    binding_generation: number;
    execution_epoch?: number;
    task_id?: string;
    source_device_id?: string;
    source_binding?: "bound" | "unbound";
    harness: string;
    harness_version?: string;
    provider_session_id?: string;
    model?: string;
    effort?: string;
    cwd?: string;
    account_id?: string;
    state: AgentState;
    active_turn_id?: string;
    queued?: number;
    last_seq?: number;
    background_count?: number;
    close_when_done?: boolean;
    rex_session_id?: string;
    rex_block_id?: string;
    rex_error?: string;
    error_code?: string;
    fork_operation_id?: string;
    source_session_id?: string;
    source_machine_id?: string;
    vm_capture_id?: string;
    vm_captured_at?: string;
    boundary?: {
        provider_session_id: string;
        provider_turn_id: string;
        seq: number;
        completed_at: string;
    };
    created_at: string;
    updated_at: string;
}
export interface AgentSend {
    input: string;
    when?: "now" | "next";
    request_id?: string;
    timeout_secs?: number;
    max_steps?: number;
}
export interface AgentMessage {
    message_id?: string;
    request_id: string;
    delivery: AgentDelivery;
    target_turn_id?: string;
    queue_state?: string;
    accepted_at?: string;
    error_code?: string;
}
export interface AgentTurn {
    turn_id: string;
    finish_reason?: AgentFinishReason;
    last_reply?: string;
    usage?: Record<string, number>;
    finished_at?: string;
}
export interface AgentEvent {
    seq: number;
    turn_id?: string;
    time?: string;
    type: string;
    payload?: unknown;
}
export interface AgentEventPage {
    items: AgentEvent[];
    next_after_seq: number;
    gap?: boolean;
    resume_after_seq?: number;
    complete?: boolean;
    error?: ErrorDetail & {
        status: number;
    };
}
export interface AgentRunSummary {
    summary_id: string;
    session_id: string;
    machine_id: string;
    turn_id: string;
    harness: string;
    model?: string;
    finish_reason: AgentFinishReason;
    finished_at: string;
    duration_ms?: number;
    usage?: Record<string, number>;
    has_error?: boolean;
}
export interface AgentRunFilters {
    machineId?: string;
    sessionId?: string;
    since?: string | Date;
}
export interface HarnessDescriptor {
    harness: string;
    installed_version?: string;
    protocol_revision?: string;
    available: boolean;
    auth_state?: string;
    reason?: string;
    models?: unknown[];
    mid_turn_input?: boolean;
    auth_modes?: string[];
    fork_boundary_capability?: boolean;
}
export type AgentLoginProvider = "codex" | "claude" | "claude-code" | "antigravity";
export type AgentLoginMethod = "device_code" | "oauth_pkce";
export interface AgentLoginFlow {
    provider: AgentLoginProvider;
    flow_id: string;
    method: AgentLoginMethod;
    authorize_url?: string;
    verification_uri?: string;
    user_code?: string;
    expires_in: number;
    interval?: number;
}
export interface AgentAccountMachineSync {
    machine_id: string;
    machine_name: string;
    account_id?: string;
    account_label?: string;
    account_email?: string;
    synced: boolean;
    error?: string;
}
export interface AgentAccountOption {
    account_id: string;
    label: string;
    account_email: string;
    plan_label: string;
    auth_method: string;
    is_default: boolean;
}
export interface AgentLoginAccount {
    account_id: string;
    provider: AgentLoginProvider;
    label: string;
    account_email: string;
    plan_label: string;
    auth_method: string;
    is_default: boolean;
    expires_at?: string | null;
    updated_at?: string | null;
    last_synced_at?: string | null;
    synced_machine_count: number;
    assigned_machine_ids: string[];
    synced_machines: AgentAccountMachineSync[];
    sync_errors: AgentAccountMachineSync[];
}
export interface AgentLoginStatus {
    provider: AgentLoginProvider;
    connected: boolean;
    default_account_id?: string;
    account_count?: number;
    account_email: string;
    plan_label?: string;
    auth_method: string;
    auto_sync: boolean;
    supported_methods: string[];
    accounts?: AgentLoginAccount[];
}
export type AgentMachineAssignmentMode = "default" | "account" | "disabled";
export interface MachineAgentAuthStatus {
    provider: AgentLoginProvider;
    account_connected: boolean;
    account_id?: string;
    account_label?: string;
    account_email: string;
    assignment_mode: AgentMachineAssignmentMode;
    assigned_account_id?: string;
    synced: boolean;
    synced_at?: string | null;
    last_error: string;
    target_paths: string[];
    available_accounts: AgentAccountOption[];
}
export interface MachineAgentAuthResponse {
    machine_id: string;
    items: MachineAgentAuthStatus[];
    results?: AgentAccountMachineSync[];
}
export type AgentInterrupt = {
    clear_queue?: boolean;
    turn_id?: never;
    message_id?: never;
} | {
    turn_id: string;
    message_id?: never;
    clear_queue?: never;
} | {
    message_id: string;
    turn_id?: never;
    clear_queue?: never;
};
export type AgentStartOptions = MachineWriteOptions & {
    timeoutMs?: number;
};
export type AgentRunOptions = AgentStartOptions & {
    sessionId?: string;
    start?: AgentStart;
    keep?: boolean;
    onEvent?: (event: AgentEvent) => void | Promise<void>;
};
export interface AgentEventOptions {
    afterSeq?: number;
    follow?: boolean;
    signal?: AbortSignal;
    onGap?: (resumeAfterSeq: number) => void;
}
export interface AgentRunResult {
    session_id: string;
    operation_id?: string;
    request_id: string;
    turn: AgentTurn;
    reason: AgentFinishReason;
    reply: string;
    kept: boolean;
    close_error?: string;
}
export declare class AgentSessionsResource {
    private readonly client;
    constructor(client: Client);
    startLogin(provider: AgentLoginProvider, options?: Omit<WriteOptions, "method"> & {
        method?: AgentLoginMethod;
        label?: string;
        accountId?: string;
    }): Promise<AgentLoginFlow>;
    listLogins(signal?: AbortSignal): Promise<{
        items: AgentLoginStatus[];
    }>;
    getLogin(provider: AgentLoginProvider, signal?: AbortSignal): Promise<AgentLoginStatus>;
    completeLogin(provider: AgentLoginProvider, flowId: string, code: string, options?: Omit<WriteOptions, "method"> & {
        label?: string;
        accountId?: string;
        autoSync?: boolean;
        setDefault?: boolean;
    }): Promise<AgentLoginStatus>;
    importLogin(provider: AgentLoginProvider, input: {
        credentialsJson?: unknown;
        setupToken?: string;
        accountEmail?: string;
        label?: string;
        accountId?: string;
        autoSync?: boolean;
        setDefault?: boolean;
    }, options?: Omit<WriteOptions, "method">): Promise<AgentLoginStatus>;
    waitForLogin(provider: "codex", flowId: string, options?: Omit<WriteOptions, "method"> & {
        timeoutMs?: number;
        label?: string;
        accountId?: string;
        autoSync?: boolean;
        setDefault?: boolean;
    }): Promise<AgentLoginStatus>;
    updateLogin(provider: AgentLoginProvider, patch: {
        autoSync?: boolean;
        defaultAccountId?: string;
    }, options?: Omit<WriteOptions, "method">): Promise<AgentLoginStatus>;
    updateLoginAccount(provider: AgentLoginProvider, accountId: string, patch: {
        label?: string;
        isDefault?: boolean;
    }, options?: Omit<WriteOptions, "method">): Promise<AgentLoginStatus>;
    deployLoginAccount(provider: AgentLoginProvider, accountId: string, target?: {
        machineId?: string;
        machineIds?: string[];
        allMachines?: boolean;
        assign?: boolean;
    }, options?: Omit<WriteOptions, "method">): Promise<{
        provider: AgentLoginProvider;
        account_id: string;
        results: AgentAccountMachineSync[];
    }>;
    logout(provider: AgentLoginProvider, options?: Omit<WriteOptions, "method"> & {
        accountId?: string;
    }): Promise<{
        provider: AgentLoginProvider;
        account_id?: string;
        disconnected: boolean;
        summary?: AgentLoginStatus;
    }>;
    getMachineAuth(machineId: string, signal?: AbortSignal): Promise<MachineAgentAuthResponse>;
    assignMachineAuth(machineId: string, provider: AgentLoginProvider, assignment: {
        mode?: AgentMachineAssignmentMode;
        accountId?: string;
        sync?: boolean;
    }, options?: Omit<WriteOptions, "method">): Promise<MachineAgentAuthResponse>;
    syncMachineAuth(machineId: string, target?: {
        provider?: AgentLoginProvider;
        accountId?: string;
    }, options?: Omit<WriteOptions, "method">): Promise<MachineAgentAuthResponse>;
    list(machineId: string, signal?: AbortSignal): AsyncGenerator<AgentSession, any, any>;
    harnesses(machineId: string, signal?: AbortSignal): Promise<{
        items: HarnessDescriptor[];
    }>;
    get(sessionId: string, signal?: AbortSignal): Promise<AgentSession>;
    byRequest(machineId: string, requestId: string, signal?: AbortSignal): Promise<AgentSession>;
    /** Submit the durable start operation and return its receipt immediately. */
    startOperation(machineId: string, spec: AgentStart, options?: MachineWriteOptions): Promise<Operation>;
    /** Start a session and wait until it can receive its first message. */
    start(machineId: string, spec: AgentStart, { timeoutMs, ...options }?: AgentStartOptions): Promise<AgentSession>;
    branch(machineId: string, forkOperationId: string, sourceSessionId: string, spec: Omit<AgentStart, "fork_operation_id" | "source_session_id">, options?: MachineWriteOptions): Promise<Operation>;
    request(sessionId: string, requestId: string, signal?: AbortSignal): Promise<AgentMessage>;
    send(sessionId: string, input: AgentSend, options?: WriteOptions): Promise<AgentMessage>;
    turn(sessionId: string, turnId: string, signal?: AbortSignal): Promise<AgentTurn>;
    eventPage(sessionId: string, afterSeq?: number, signal?: AbortSignal): Promise<AgentEventPage>;
    watch(sessionId: string, options?: Omit<AgentEventOptions, "follow">): AsyncGenerator<AgentEvent, any, any>;
    private eventPages;
    events(sessionId: string, { afterSeq, follow, signal, onGap }?: AgentEventOptions): AsyncGenerator<AgentEvent>;
    interrupt(sessionId: string, target?: AgentInterrupt, options?: WriteOptions): Promise<AgentSession>;
    respond(sessionId: string, providerRequestId: string, response: Record<string, unknown>, options?: WriteOptions): Promise<AgentSession>;
    close(sessionId: string, whenDone?: boolean, options?: WriteOptions): Promise<AgentSession>;
    runs(machineIdOrFilters?: string | AgentRunFilters, signal?: AbortSignal): AsyncGenerator<AgentRunSummary, any, any>;
    history(machineIdOrFilters?: string | AgentRunFilters, signal?: AbortSignal): AsyncGenerator<AgentRunSummary, any, any>;
    wait(sessionId: string, requestId: string, options?: WaitOptions<AgentTurn | undefined>): Promise<AgentTurn>;
    private waitWithEvents;
    run(machineId: string, input: AgentSend, options?: AgentRunOptions): Promise<AgentRunResult>;
}
export declare class AgentEventGap extends Error {
    readonly resumeAfterSeq: number;
    constructor(resumeAfterSeq: number);
}
