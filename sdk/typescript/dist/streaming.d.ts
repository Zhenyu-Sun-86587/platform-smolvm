import type { Client, PlatformEvent } from "./index.js";
export declare function query(path: string, params: Record<string, string>): string;
export interface WaitOptions<T> {
    timeoutMs?: number;
    signal?: AbortSignal;
    onUpdate?: (value: T) => void;
}
export declare function observeUntil<T>(resource: string, id: string, read: (signal: AbortSignal) => Promise<T>, done: (value: T) => boolean, { timeoutMs, signal, onUpdate }?: WaitOptions<T>): Promise<T>;
export declare function checkedInteger(value: number, name: string, min?: number, max?: number): number;
export declare function decodeBytes(encoded: string | undefined): Uint8Array<ArrayBuffer>;
export declare function retryRead<T>(read: () => Promise<T>, signal?: AbortSignal): Promise<T>;
export interface FollowEventsOptions {
    lastEventId?: string;
    reconnectDelayMs?: number;
    signal?: AbortSignal;
    until?: (event: PlatformEvent) => boolean;
}
export declare function followEvents(client: Client, { lastEventId, reconnectDelayMs, signal, until }?: FollowEventsOptions): AsyncGenerator<PlatformEvent>;
