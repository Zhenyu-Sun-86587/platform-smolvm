import { GuestLocalBridgeResource } from "./guest-local-bridge.js";
import type { Client } from "./index.js";
export interface LocalCDPBrowser {
    on(event: "disconnected", listener: () => void): unknown;
}
export interface LocalBrowserConnector<B extends LocalCDPBrowser> {
    connectOverCDP(endpoint: string, options?: {
        timeout?: number;
    }): Promise<B>;
}
export interface LocalBrowserOptions {
    device: string;
    signal?: AbortSignal;
    timeoutMs?: number;
    sandboxctl?: string;
}
export declare class NodeGuestLocalBridgeResource extends GuestLocalBridgeResource {
    private readonly relayPort;
    constructor(client: Client, relayPort: number);
    connectBrowser<B extends LocalCDPBrowser>(chromium: LocalBrowserConnector<B>, { device, signal, timeoutMs, sandboxctl }: LocalBrowserOptions): Promise<B>;
}
