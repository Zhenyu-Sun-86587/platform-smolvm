import { Client } from "./index.js";
import type { FileUploadOptions } from "./resources.js";
import type { ClientOptions } from "./transport.js";
export * from "./index.js";
export * from "./node-guest.js";
export * from "./guest-local-bridge.js";
export interface NodeClientOptions extends ClientOptions {
    /** DNS, TCP and TLS connection deadline. Defaults to 10 seconds. */
    connectTimeoutMs?: number;
}
export declare class NodeClient extends Client {
    private readonly agent?;
    private readonly socketLifetime;
    private readonly bearer;
    private readonly nodeOptions;
    constructor(url: string, token?: string, { connectTimeoutMs, ...options }?: NodeClientOptions);
    withOrganization(organization: string): NodeClient;
    close(): void;
    desktopSocket(id: string, signal?: AbortSignal): Promise<WebSocket>;
    uploadFromPath(id: string, path: string, filename: string, options?: FileUploadOptions): Promise<import("./index.js").GuestFileUpload>;
    downloadToPath(id: string, path: string, filename: string, signal?: AbortSignal): Promise<void>;
}
