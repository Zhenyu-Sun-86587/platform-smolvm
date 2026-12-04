import type { Client, CreateMachine, Machine, Operation, WriteOptions } from "./index.js";
import type { EnvironmentRevision } from "./environment.js";
import type { PageOptions } from "./resources.js";
export type SpecSize = {
    cpu_count?: number;
    memory_mib?: number;
    storage_gib?: number;
    overlay_gib?: number;
};
export type SpecDeleteAfter = {
    seconds: number;
    cron?: never;
} | {
    cron: string;
    seconds?: never;
};
export type SpecAgent = "claude-code" | "codex" | "antigravity";
export type MachineSpec = {
    version: 1;
    base?: string;
    size?: SpecSize;
    env?: Record<string, string>;
    secrets?: Record<string, string>;
    labels?: Record<string, string>;
    connections?: Record<string, string>;
    agents?: SpecAgent[];
    networks?: string[];
    isolated?: boolean;
    packages?: string[];
    delete_after?: SpecDeleteAfter;
    auto_suspend?: boolean;
    auto_hibernate?: boolean;
    idle_ignore_outbound?: boolean;
    live_compute_growth?: boolean;
    memory_fork_profile?: string;
};
type NullableFields<T> = {
    [P in keyof T]?: T[P] | null;
};
export type RestoreMachineSpec = Pick<MachineSpec, "version" | "labels" | "env" | "networks" | "isolated">;
export type MachineSpecPatch = NullableFields<Omit<MachineSpec, "size" | "env" | "secrets" | "labels" | "delete_after" | "isolated" | "connections" | "agents">> & {
    size?: NullableFields<SpecSize> | null;
    env?: Record<string, string | null> | null;
    secrets?: Record<string, string | null> | null;
    labels?: Record<string, string | null> | null;
    delete_after?: {
        seconds?: number | null;
        cron?: string | null;
    } | null;
};
type SpecSettings = Pick<MachineSpec, "auto_suspend" | "auto_hibernate" | "idle_ignore_outbound" | "live_compute_growth" | "memory_fork_profile">;
/** Builds creation Specs. Every call allocates a new builder, and build returns a detached value. */
export declare class MachineSpecBuilder {
    #private;
    constructor(initial?: Partial<MachineSpec>);
    build(): MachineSpec;
    withBase(base: string): MachineSpecBuilder;
    withSize(size: SpecSize): MachineSpecBuilder;
    withEnv(env: Readonly<Record<string, string>>): MachineSpecBuilder;
    withSecrets(secrets: Readonly<Record<string, string>>): MachineSpecBuilder;
    withLabels(labels: Readonly<Record<string, string>>): MachineSpecBuilder;
    isolated(enabled?: boolean): MachineSpecBuilder;
    withConnections(connections: Readonly<Record<string, string>>): MachineSpecBuilder;
    withAgents(...agents: SpecAgent[]): MachineSpecBuilder;
    withNetworks(...networks: string[]): MachineSpecBuilder;
    withPackages(...packages: string[]): MachineSpecBuilder;
    withDeleteAfter(rule: SpecDeleteAfter): MachineSpecBuilder;
    withSettings(settings: SpecSettings): MachineSpecBuilder;
}
export type SpecExpectation = {
    expected_revision: number;
    expected_hash?: string;
} | {
    expected_revision?: number;
    expected_hash: string;
};
export type MachineSpecPackage = {
    index: number;
    command: string;
    state: "pending" | "running" | "done" | "failed" | "skipped";
    attempts: number;
    task_id?: string;
    stdout?: string;
    stderr?: string;
    operation_id?: string;
    selected?: boolean;
    started_at?: string;
    error?: string;
    execution?: unknown;
};
export type MachineSpecObserved = {
    power: string;
    resources?: unknown;
    resource_source: string;
    resource_error?: string;
    networks: {
        networks: string[];
        policy_revision: number;
        applied_revision: number;
        status: string;
    };
    lifecycle?: unknown;
    environment_revision?: EnvironmentRevision;
    operation?: Operation;
};
export type MachineSpecView = {
    machine_id: string;
    created: MachineSpec | null;
    current: MachineSpec;
    revision: number;
    hash: string;
    adopted_at?: string;
    observed: MachineSpecObserved;
    packages: MachineSpecPackage[] | null;
    delete_at?: string;
    expiry_error?: string;
};
export type SpecChange = {
    path: string;
    before?: unknown;
    after?: unknown;
    effect: "live" | "reboot_recommended" | "reboot" | "refused";
    reason: string;
};
export type MachineSpecPlan = {
    machine_id: string;
    revision: number;
    hash: string;
    next: MachineSpec;
    changes: SpecChange[] | null;
    applicable: boolean;
};
export type MachineSpecResult = {
    status: "applied" | "pending" | "partial" | "refused" | "superseded" | "unknown";
    plan: MachineSpecPlan;
    spec: MachineSpecView;
    operation?: Operation;
};
export type MachineLabels = {
    machine_id: string;
    labels: Record<string, string>;
    revision: number;
    hash: string;
};
export type MachineLabelPatch = {
    set?: Record<string, string>;
    remove?: readonly string[];
    replace_all?: never;
} | {
    set?: never;
    remove?: never;
    replace_all: Record<string, string>;
};
export type LabeledMachine = Machine & {
    labels?: Record<string, string>;
};
type WithSpec = Pick<CreateMachine, "name" | "start" | "placement" | "boot_mode" | "runtime_instance_id" | "network" | "isolated">;
export declare const machineSpecPath: (id: string) => string;
export declare function machineLabelQuery(selectors: readonly string[]): string;
export declare class MachineSpecsResource {
    private readonly client;
    constructor(client: Client);
    get(id: string, signal?: AbortSignal): Promise<MachineSpecView>;
    create(machine: WithSpec, spec: MachineSpec | MachineSpecBuilder, options?: WriteOptions): Promise<Operation>;
    plan(id: string, patch: MachineSpecPatch, expected?: SpecExpectation, signal?: AbortSignal): Promise<MachineSpecPlan>;
    apply(id: string, patch: MachineSpecPatch, expected: SpecExpectation, options?: WriteOptions): Promise<MachineSpecResult>;
    /**
     * Recheck the current Spec and retry revision conflicts, with at most three attempts.
     * The transform can run more than once. Keep it free of external writes and other side effects.
     */
    update(id: string, transform: (current: MachineSpec) => MachineSpecPatch, options?: Pick<WriteOptions, "signal">): Promise<MachineSpecResult>;
    validateYAML(yaml: string, mode: "spec", signal?: AbortSignal): Promise<MachineSpec>;
    validateYAML(yaml: string, mode: "patch", signal?: AbortSignal): Promise<MachineSpecPatch>;
    exportYAML(id: string, view?: "current" | "created", signal?: AbortSignal): Promise<Response>;
    retryPackage(id: string, index: number, options?: WriteOptions): Promise<{
        state: "pending";
    }>;
    getLabels(id: string, signal?: AbortSignal): Promise<MachineLabels>;
    updateLabels(id: string, labels: MachineLabelPatch, expected: SpecExpectation, options?: WriteOptions): Promise<MachineLabels>;
    listByLabels(selectors: readonly string[], { limit, signal }?: Omit<PageOptions, "cursor">): AsyncGenerator<LabeledMachine, any, any>;
    listPageByLabels(selectors: readonly string[], options?: PageOptions): Promise<import("./index.js").Page<LabeledMachine>>;
}
export {};
