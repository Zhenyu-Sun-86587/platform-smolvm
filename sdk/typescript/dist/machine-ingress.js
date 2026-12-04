export const machineIngressPath = (machine) => `machines/${encodeURIComponent(machine)}/ingress`;
export function machineIngress(client, machine) {
    const path = machineIngressPath(machine);
    const raw = (port) => `${path}/raw/${port}`;
    const domain = (host) => `${path}/domains/${encodeURIComponent(host)}`;
    return {
        get: (signal) => client.get(path, signal),
        settings: (body, options) => client.mutate(path + "/settings", body, { ...options, method: "PUT" }),
        raw: {
            set: (port, protocols = ["tcp"], options) => client.mutate(raw(port), { protocols }, { ...options, method: "PUT" }),
            remove: (port, options) => client.mutate(raw(port), {}, { ...options, method: "DELETE" }),
        },
        domains: {
            plan: (host, signal, proxySubdomains = false) => client.get(domain(host) + "/plan" + (proxySubdomains ? "?proxy_subdomains=true" : ""), signal),
            confirm: (host, options) => client.mutate(domain(host), { confirm: true, proxy_subdomains: options?.proxySubdomains }, { ...options, method: "PUT" }),
            remove: (host, options) => client.mutate(domain(host), {}, { ...options, method: "DELETE" }),
        },
    };
}
export class MachineIngressResource {
    client;
    constructor(client) {
        this.client = client;
    }
    get(id, signal) { return machineIngress(this.client, id).get(signal); }
    configure(id, settings, options) {
        return machineIngress(this.client, id).settings(settings, options);
    }
}
export class PortsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    async list(id, signal) {
        return (await this.client.ingress.get(id, signal)).raw_ports;
    }
    publish(id, port, protocols, options) {
        return machineIngress(this.client, id).raw.set(port, protocols, options);
    }
    remove(id, port, options) {
        return machineIngress(this.client, id).raw.remove(port, options);
    }
}
export class DomainsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    async list(id, signal) {
        return (await this.client.ingress.get(id, signal)).domains;
    }
    plan(id, host, signal, proxySubdomains = false) {
        return machineIngress(this.client, id).domains.plan(host, signal, proxySubdomains);
    }
    confirm(id, host, options) {
        return machineIngress(this.client, id).domains.confirm(host, options);
    }
    remove(id, host, options) {
        return machineIngress(this.client, id).domains.remove(host, options);
    }
}
