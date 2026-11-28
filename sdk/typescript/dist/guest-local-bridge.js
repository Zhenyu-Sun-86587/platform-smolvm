const guestLocalBridgePath = "guest/local-bridge";
function requestPath(requestId) {
    if (!/^br_[0-9a-f]{32}$/.test(requestId))
        throw new Error("Invalid bridge request ID");
    return guestLocalBridgePath + "/requests/" + requestId;
}
function grantHeaders(grantId) {
    return grantId ? { "X-Guest-Bridge-Grant": grantId } : undefined;
}
export class GuestLocalBridgeResource {
    client;
    constructor(client) {
        this.client = client;
    }
    devices(signal) {
        return this.client.get(guestLocalBridgePath + "/devices", signal);
    }
    async submit(request, signal) {
        requestPath(request.request_id);
        const response = await this.client.response(guestLocalBridgePath + "/requests", {
            method: "POST", signal, headers: { "Content-Type": "application/json" }, body: JSON.stringify(request),
        });
        const receipt = await response.json();
        if (response.status !== 202 || receipt.request_id !== request.request_id || !receipt.device_id) {
            throw new Error("Guest relay returned an invalid local bridge receipt");
        }
        return receipt;
    }
    async receipt(requestId, { grantId, signal } = {}) {
        const response = await this.client.response(requestPath(requestId) + "/receipt", {
            signal, headers: grantHeaders(grantId),
        });
        const receipt = await response.json();
        if (receipt.request_id !== requestId)
            throw new Error("Guest relay returned an invalid local bridge receipt");
        return receipt;
    }
    /** The original result is 202 while pending and a byte stream at 200. */
    result(requestId, { grantId, signal } = {}) {
        return this.client.response(requestPath(requestId), { signal, headers: grantHeaders(grantId) });
    }
}
