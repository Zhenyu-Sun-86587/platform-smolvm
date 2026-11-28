import type { Client, PageOptions, WriteOptions } from "./index.js";
export interface DeviceMetadata {
    label: string;
    platform: string;
    client_version: string;
}
export interface DeviceAuthorization extends DeviceMetadata {
    authorization_id: string;
    state: "pending" | "approved" | "denied" | "cancelled" | "expired" | "consumed";
    expires_at: string;
    device_id?: string;
}
export interface DeviceAuthorizationStart extends DeviceAuthorization {
    user_code: string;
    verification_uri: string;
    poll_interval_seconds: number;
}
export interface Device extends DeviceMetadata {
    device_id: string;
    credential_id: string;
    revision: number;
    state: string;
    enabled: boolean;
    connected: boolean;
    capabilities: string[];
    created_at: string;
    last_seen_at: string;
    expires_at: string;
    revoked_at?: string;
}
export interface DeviceExchange {
    device: Device;
    credential: string;
}
/** Generate an enrollment proof and its public challenge. Keep the proof with the requesting client. */
export declare function createDeviceExchangeProof(): Promise<{
    proof: string;
    challenge: string;
}>;
export declare class DevicesResource {
    private readonly client;
    constructor(client: Client);
    list(signal?: AbortSignal): AsyncGenerator<Device, any, any>;
    listPage(options?: PageOptions): Promise<import("./index.js").Page<Device>>;
    get(id: string, signal?: AbortSignal): Promise<Device>;
    revoke(id: string, options?: WriteOptions): Promise<Device>;
    start(metadata: DeviceMetadata, exchangeChallenge: string, signal?: AbortSignal): Promise<DeviceAuthorizationStart>;
    status(id: string, exchangeProof: string, signal?: AbortSignal): Promise<DeviceAuthorization>;
    cancel(id: string, exchangeProof: string, signal?: AbortSignal): Promise<DeviceAuthorization>;
    exchange(id: string, exchangeProof: string, signal?: AbortSignal): Promise<DeviceExchange>;
    /** Review using the same-origin browser session and its CSRF token. */
    review(id: string, userCode: string, signal?: AbortSignal): Promise<DeviceAuthorization>;
    decide(id: string, userCode: string, decision: "approve" | "deny", options?: WriteOptions): Promise<DeviceAuthorization>;
    private post;
}
export interface GuestGrantSpec {
    source_machine_id: string;
    action: "machine.list" | "machine.read" | "machine.create" | "machine.fork" | "machine.delete" | "machine.exec" | "machine.task" | "machine.files" | "local_bridge.read" | "credential_proxy.use" | "git.credentials.use";
    target_machine_id?: string;
    expires_at: string;
    maximum_uses: number;
    maximum_concurrent?: number;
    proxy_id?: string;
    limits?: {
        max_children?: number;
        max_total_memory_mib?: number;
        create?: {
            template_id: string;
            runtime_instance_id: string;
            cpu_count: number;
            memory_mib: number;
            network_id?: string;
        };
        child_identity_uses?: number;
        max_bridge_result_bytes?: number;
    };
    automatic?: boolean;
    scope?: "target" | "self" | "created" | "self_and_created";
}
export interface GuestGrant extends GuestGrantSpec {
    grant_id: string;
    revision: number;
    used_count: number;
    revoked_at?: string;
}
export declare class GuestGrantsResource {
    private readonly client;
    constructor(client: Client);
    list(signal?: AbortSignal): AsyncGenerator<GuestGrant, any, any>;
    listPage(options?: PageOptions): Promise<import("./index.js").Page<GuestGrant>>;
    create(spec: GuestGrantSpec, options?: WriteOptions): Promise<Pick<GuestGrant, "revision" | "grant_id">>;
    credential(id: string, ttlSeconds: number, options?: WriteOptions): Promise<{
        grant_id: string;
        status: "issued";
        token?: string;
    }>;
    revoke(id: string, revision: number, options?: WriteOptions): Promise<{
        grant_id: string;
        status: "revoked";
        revision: number;
    }>;
}
