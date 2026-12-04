export declare const guestTargetHeader = "X-Guest-Target-Machine";
export type Fetcher = (url: URL, init: RequestInit) => Promise<Response>;
export interface ClientOptions {
    fetch?: Fetcher;
    organization?: string;
    /** Limit the whole HTTP exchange, including response consumption. Zero disables it. */
    requestTimeoutMs?: number;
    /** Limit the time until HTTP response headers. Zero disables it. */
    responseHeadersTimeoutMs?: number;
}
export declare function timeoutSignal(ms: number | undefined): AbortSignal | undefined;
export declare function combineSignals(...signals: (AbortSignal | null | undefined)[]): AbortSignal;
export declare class FetchTransport {
    private readonly closed;
    private readonly options;
    constructor(options: ClientOptions);
    fetch(url: URL, init: RequestInit): Promise<Response>;
    get signal(): AbortSignal;
    close(): void;
}
export declare function pause(ms: number, signal?: AbortSignal): Promise<void>;
