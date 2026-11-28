import type { Client } from "./index.js";
export interface GuestLocalBridgeDevice {
    device_id: string;
    label: string;
    platform?: string;
    client_version?: string;
    capabilities: string[];
    enabled: boolean;
    connected: boolean;
    last_seen_at?: string;
}
export interface GuestLocalBridgeDevices {
    devices: GuestLocalBridgeDevice[];
    default_device_id?: string;
    source_device_id?: string;
    source_binding?: "bound" | "unbound";
}
export interface GuestLocalBridgeRequest {
    request_id: string;
    type: "file_list" | "file_read" | "clipboard_png";
    expires_at: string;
    device?: string;
    share?: string;
    head?: number;
    tail?: number;
    range?: string;
}
export interface GuestLocalBridgeReceipt {
    request_id: string;
    state: string;
    device_id?: string;
    source_device_id?: string;
    source_binding?: "bound" | "unbound";
    grant_id?: string;
    expires_at?: string;
    last_known_state?: string;
    error_code?: string;
}
export interface GuestLocalBridgeReadOptions {
    grantId?: string;
    signal?: AbortSignal;
}
export declare class GuestLocalBridgeResource {
    private readonly client;
    constructor(client: Client);
    devices(signal?: AbortSignal): Promise<GuestLocalBridgeDevices>;
    submit(request: GuestLocalBridgeRequest, signal?: AbortSignal): Promise<GuestLocalBridgeReceipt>;
    receipt(requestId: string, { grantId, signal }?: GuestLocalBridgeReadOptions): Promise<GuestLocalBridgeReceipt>;
    /** The original result is 202 while pending and a byte stream at 200. */
    result(requestId: string, { grantId, signal }?: GuestLocalBridgeReadOptions): Promise<Response>;
}
