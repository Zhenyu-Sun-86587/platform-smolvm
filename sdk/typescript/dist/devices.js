import { checkedInteger } from "./streaming.js";
/** Generate an enrollment proof and its public challenge. Keep the proof with the requesting client. */
export async function createDeviceExchangeProof() {
    const random = crypto.getRandomValues(new Uint8Array(32));
    const proof = btoa(String.fromCharCode(...random)).replace(/=/g, "").replace(/\+/g, "-").replace(/\//g, "_");
    const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(proof));
    const challenge = Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, "0")).join("");
    return { proof, challenge };
}
const authorizations = "auth/device-authorizations";
const authorization = (id) => authorizations + "/" + encodeURIComponent(id);
const device = (id) => "devices/" + encodeURIComponent(id);
export class DevicesResource {
    client;
    constructor(client) {
        this.client = client;
    }
    list(signal) { return this.client.pages("devices", 100, signal); }
    listPage(options) { return this.client.page("devices", options); }
    get(id, signal) { return this.client.get(device(id), signal); }
    async revoke(id, options = {}) {
        const revision = options.revision ?? (await this.get(id, options.signal)).revision;
        return this.client.mutate(device(id), {}, { ...options, method: "DELETE", revision });
    }
    start(metadata, exchangeChallenge, signal) {
        return this.post(authorizations, { ...metadata, exchange_challenge: exchangeChallenge }, signal);
    }
    status(id, exchangeProof, signal) {
        return this.post(authorization(id) + "/status", { exchange_proof: exchangeProof }, signal);
    }
    cancel(id, exchangeProof, signal) {
        return this.post(authorization(id) + "/cancel", { exchange_proof: exchangeProof }, signal);
    }
    exchange(id, exchangeProof, signal) {
        return this.post(authorization(id) + "/exchange", { exchange_proof: exchangeProof }, signal);
    }
    /** Review using the same-origin browser session and its CSRF token. */
    async review(id, userCode, signal) {
        await this.client.control(signal);
        return this.post(authorization(id) + "/review", { user_code: userCode }, signal);
    }
    decide(id, userCode, decision, options) {
        return this.client.mutate(authorization(id) + "/decision", {
            user_code: userCode, decision: decision === "approve" ? "approved" : "denied",
        }, { ...options, method: "POST" });
    }
    async post(path, body, signal) {
        const response = await this.client.response(path, {
            method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body), signal,
        });
        return response.json();
    }
}
export class GuestGrantsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    list(signal) { return this.client.pages("guest-grants", 100, signal); }
    listPage(options) { return this.client.page("guest-grants", options); }
    create(spec, options) {
        return this.client.mutate("guest-grants", spec, { ...options, method: "POST" });
    }
    credential(id, ttlSeconds, options) {
        checkedInteger(ttlSeconds, "ttlSeconds", 1, 600);
        return this.client.mutate("guest-grants/" + encodeURIComponent(id) + "/credential", { ttl_seconds: ttlSeconds }, { ...options, method: "POST" });
    }
    revoke(id, revision, options) {
        return this.client.mutate("guest-grants/" + encodeURIComponent(id), {}, { ...options, method: "DELETE", revision });
    }
}
