import type { Client, WriteOptions } from "./index.js";
export type EnvironmentKind = "env" | "secret";
export type EnvironmentScope = "global" | "unattached";
export interface EnvironmentRevision {
    catalog: number;
    machine: number;
}
export interface EnvironmentReference {
    kind: EnvironmentKind;
    name: string;
    scope: EnvironmentScope;
}
type HostBoundOptions = {
    domains?: string[];
    replace_in?: string[];
};
export interface EnvironmentEntry extends EnvironmentReference, HostBoundOptions {
    value?: string;
    secret_ref?: string;
    version: number;
    status: string;
    updated_at: string;
}
interface HostBoundDelivery {
    host_bound_delivery?: "applied" | "pending";
    host_bound_delivery_error?: string;
}
export interface EnvironmentCatalog extends HostBoundDelivery {
    revision: number;
    items: EnvironmentEntry[];
}
export interface EnvironmentChange extends EnvironmentReference, HostBoundDelivery {
    revision: number;
    from_scope?: EnvironmentScope;
    version: number;
    updated_machine_bindings?: number;
    status: string;
}
export interface MachineEnvironmentSpec {
    env?: Record<string, string>;
    bindings?: Record<string, EnvironmentReference>;
}
export interface MachineEnvironment extends HostBoundDelivery {
    machine_id: string;
    revision: EnvironmentRevision;
    configuration: MachineEnvironmentSpec & {
        revision: number;
    };
    effective: (EnvironmentReference & {
        variable: string;
        status: string;
        version?: number;
        delivery?: string;
    })[];
    applies_to: string;
    consumers: string[];
}
export interface HostBoundTrust {
    status: "unavailable" | "not_configured" | "execution_required" | "trust_required" | "installed";
    machine_revision: number;
    reason_code?: string;
    execution_epoch?: number;
    ca_sha256?: string;
}
export interface HostBoundTrustReceipt {
    status: "installed";
    execution_epoch: number;
    ca_sha256: string;
}
export declare class EnvironmentResource {
    private readonly client;
    constructor(client: Client);
    catalog(signal?: AbortSignal): Promise<EnvironmentCatalog>;
    machine(id: string, signal?: AbortSignal): Promise<MachineEnvironment>;
    configure(id: string, spec: MachineEnvironmentSpec, options: WriteOptions & {
        revision: number;
    }): Promise<MachineEnvironment>;
    hostBoundTrust(id: string, signal?: AbortSignal): Promise<HostBoundTrust>;
    installHostBoundTrust(id: string, executionEpoch: number, options: WriteOptions & {
        revision: number;
    }): Promise<HostBoundTrustReceipt>;
}
type EntryOptions = WriteOptions & {
    revision: number;
    version?: number;
};
type SetEntryOptions<K extends EnvironmentKind> = EntryOptions & (K extends "secret" ? HostBoundOptions & {
    preserve_host_bound?: boolean;
} : Record<never, never>);
export declare class EnvironmentEntriesResource<K extends EnvironmentKind> {
    private readonly client;
    private readonly kind;
    constructor(client: Client, kind: K);
    list(signal?: AbortSignal): Promise<{
        items: EnvironmentEntry[];
        revision: number;
        host_bound_delivery?: "applied" | "pending";
        host_bound_delivery_error?: string;
    }>;
    set(scope: EnvironmentScope, name: string, value: string, options: SetEntryOptions<K>): Promise<EnvironmentChange>;
    remove(scope: EnvironmentScope, name: string, { version, ...options }: EntryOptions): Promise<EnvironmentChange>;
    move(scope: EnvironmentScope, name: string, target: EnvironmentScope, { version, ...options }: EntryOptions): Promise<EnvironmentChange>;
    private path;
}
export {};
