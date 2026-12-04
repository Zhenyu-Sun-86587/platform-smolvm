export const guestTargetHeader = "X-Guest-Target-Machine";
export function timeoutSignal(ms) {
    if (ms === undefined || ms === 0)
        return undefined;
    if (!Number.isSafeInteger(ms) || ms < 0 || ms > 0x7fffffff) {
        throw new RangeError("Timeout must be an integer between 0 and 2147483647 milliseconds");
    }
    return AbortSignal.timeout(ms);
}
export function combineSignals(...signals) {
    return AbortSignal.any(signals.filter((signal) => signal != null));
}
export class FetchTransport {
    closed = new AbortController();
    options;
    constructor(options) { this.options = { ...options }; }
    async fetch(url, init) {
        const headersDeadline = new AbortController();
        const signal = combineSignals(init.signal, this.closed.signal, timeoutSignal(this.options.requestTimeoutMs), headersDeadline.signal);
        signal.throwIfAborted();
        const ms = this.options.responseHeadersTimeoutMs;
        let timer;
        if (ms !== undefined && ms !== 0) {
            if (!Number.isSafeInteger(ms) || ms < 0 || ms > 0x7fffffff) {
                throw new RangeError("Header timeout must be an integer between 0 and 2147483647 milliseconds");
            }
            timer = setTimeout(() => headersDeadline.abort(new DOMException("Timed out receiving response headers", "TimeoutError")), ms);
        }
        try {
            const fetcher = this.options.fetch ?? globalThis.fetch;
            const response = await fetcher(url, { ...init, signal, redirect: "manual" });
            if (response.type === "opaqueredirect" || [301, 302, 303, 307, 308].includes(response.status)) {
                await response.body?.cancel();
                throw new TypeError("The platform API returned an unexpected redirect");
            }
            return response;
        }
        finally {
            clearTimeout(timer);
        }
    }
    get signal() { return this.closed.signal; }
    close() { this.closed.abort(new DOMException("Client closed", "AbortError")); }
}
export function pause(ms, signal) {
    return new Promise((resolve, reject) => {
        signal?.throwIfAborted();
        const timer = setTimeout(() => {
            signal?.removeEventListener("abort", abort);
            resolve();
        }, ms);
        const abort = () => {
            clearTimeout(timer);
            reject(signal?.reason);
        };
        signal?.addEventListener("abort", abort, { once: true });
    });
}
