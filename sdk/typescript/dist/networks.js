import { machine, service } from "./index.js";
export class NetworksResource {
    client;
    constructor(client) {
        this.client = client;
    }
    list(signal) { return this.client.listPrivateNetworks(signal); }
    getMachine(id, signal) { return this.client.getMachineNetwork(id, signal); }
    setDefaults(defaults, options) { return this.client.setNetworkDefaults(defaults, options); }
    membership(id, signal) {
        return this.client.get(machine(id) + "/networks", signal);
    }
    replaceMembership(id, labels, options) {
        return this.client.mutate(machine(id) + "/networks", { networks: labels }, { ...options, method: "PUT" });
    }
    getEgressAllowlist(id, signal) {
        return this.client.get(machine(id) + "/egress-allowlist", signal);
    }
    setEgressAllowlist(id, entries, options) {
        return this.client.mutate(machine(id) + "/egress-allowlist", { entries }, { ...options, method: "PUT" });
    }
}
export class ServicesResource {
    client;
    constructor(client) {
        this.client = client;
    }
    list(id, signal) { return this.client.listServices(id, signal); }
    listPage(id, options) { return this.client.page(machine(id) + "/services", options); }
    get(id, signal) { return this.client.getService(id, signal); }
    create(id, spec, options) { return this.client.expose(id, spec, options); }
    update(id, patch, options) {
        return this.client.mutate(service(id), patch, { ...options, method: "PATCH" });
    }
    remove(id, options) {
        return this.client.mutate(service(id), {}, { ...options, method: "DELETE" });
    }
}
export class ProxiesResource {
    client;
    constructor(client) {
        this.client = client;
    }
    async getDefault(id, signal) {
        return (await this.client.ingress.get(id, signal)).default_https;
    }
    setDefault(id, mode, options) {
        return this.client.ingress.configure(id, mode, options);
    }
    async *list(id, signal) {
        for await (const proxy of this.client.services.list(id, signal)) {
            if (isHTTPProxy(proxy))
                yield proxy;
        }
    }
    create(id, spec, options) {
        return this.client.services.create(id, spec, options);
    }
    async get(id, signal) {
        const proxy = await this.client.services.get(id, signal);
        if (!isHTTPProxy(proxy))
            throw new TypeError("The selected service is not an HTTP proxy");
        return proxy;
    }
    update(id, patch, options) {
        return this.client.services.update(id, patch, options);
    }
    remove(id, options) {
        return this.client.services.remove(id, options);
    }
}
function isHTTPProxy(service) {
    return service.protocol === "http" || service.protocol === "https";
}
