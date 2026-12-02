import type { Client, Mutation, WriteOptions } from "./index.js";
import type { WaitOptions } from "./streaming.js";
export interface ComposioConnection {
    id: string;
    toolkit: string;
    alias: string;
    status: "pending" | "active" | "expired" | "canceled" | "failed" | "unknown";
    redirect_url?: string;
    connected_account_id?: string;
    auth_config_id?: string;
    expires_at?: string;
    cancellation_pending?: boolean;
}
export interface ComposioProject {
    configured: boolean;
    base_url?: string;
    api_key_configured: boolean;
    webhook_secret_configured: boolean;
    webhook_url?: string;
    subscription_id?: string;
}
export interface ComposioProjectConfig {
    base_url?: string;
    api_key?: string;
    webhook_secret?: string;
}
export interface ComposioProjectUsage {
    from: number;
    to: number;
    entities: Record<string, {
        unit: string;
        total_quantity: string;
        event_count: number;
    }>;
    instant_charge_usd: string;
}
export interface ComposioBinding {
    machine_id: string;
    toolkit: string;
    connection_id: string;
    alias?: string;
    status?: ComposioConnection["status"];
}
export type ComposioSchema = boolean | Record<string, unknown>;
export interface ComposioCatalogueEntry {
    slug: string;
    name: string;
    toolkit: string;
    version?: string;
    schema_hash: string;
}
export interface ComposioCatalogue {
    sdk_version: string;
    toolkit: string;
    schema_hash: string;
    tools: (ComposioCatalogueEntry & {
        input_schema: ComposioSchema;
        output_schema?: ComposioSchema;
    })[];
    triggers: (ComposioCatalogueEntry & {
        config_schema?: ComposioSchema;
        payload_schema?: ComposioSchema;
    })[];
}
export interface ComposioExecution {
    id: string;
    toolkit: string;
    tool_slug: string;
    connection_id?: string;
    schema_hash?: string;
    state: "preparing" | "dispatching" | "completed" | "failed" | "blocked" | "not_dispatched" | "unknown";
    effect: "none" | "applied" | "unknown";
    code?: string;
    provider_log_id?: string;
    provider_request_id?: string;
    provider_session_id?: string;
    data?: unknown;
    updated_at: number;
}
export interface ComposioInvokeOptions {
    schemaHash?: string;
    intent?: Mutation;
    signal?: AbortSignal;
}
export declare class ComposioToolError extends Error {
    readonly execution: ComposioExecution;
    constructor(execution: ComposioExecution);
}
export declare class ComposioExecutionUnknown extends Error {
    readonly executionId: string;
    constructor(executionId: string, cause: unknown);
}
export declare class ComposioResource {
    private readonly client;
    constructor(client: Client);
    connections(signal?: AbortSignal): Promise<ComposioConnection[]>;
    connection(id: string, signal?: AbortSignal): Promise<ComposioConnection>;
    connect(toolkit: string, alias: string, options?: WriteOptions): Promise<ComposioConnection>;
    cancelConnection(id: string, options?: WriteOptions): Promise<ComposioConnection>;
    waitConnection(id: string, options?: WaitOptions<ComposioConnection>): Promise<ComposioConnection>;
    bindings(machine: string, signal?: AbortSignal): Promise<ComposioBinding[]>;
    bind(machine: string, toolkit: string, connection: string, options?: WriteOptions): Promise<ComposioBinding>;
    catalogue(toolkit: string, connection: string, signal?: AbortSignal): Promise<ComposioCatalogue>;
    generateTypes(toolkit: string, connection: string, signal?: AbortSignal): Promise<string>;
    catalogueSource(toolkit: string, connection: string, format: "typescript" | "automation-typescript", signal?: AbortSignal): Promise<string>;
    project(signal?: AbortSignal): Promise<ComposioProject>;
    projectUsage(signal?: AbortSignal): Promise<ComposioProjectUsage>;
    configureProject(config: ComposioProjectConfig, options?: WriteOptions): Promise<ComposioProject>;
    setWebhook(url: string, options?: WriteOptions): Promise<ComposioProject>;
    execution(id: string, signal?: AbortSignal): Promise<ComposioExecution>;
    providerLog(id: string, signal?: AbortSignal): Promise<{
        id: string;
        status: string;
        timestamp: string;
    }>;
    execute(toolkit: string, slug: string, connection: string, args: object, options?: ComposioInvokeOptions): Promise<ComposioExecution>;
    invoke<T = unknown>(toolkit: string, slug: string, connection: string, args: object, options?: ComposioInvokeOptions): Promise<{
        data: T;
        execution: ComposioExecution;
    }>;
}
