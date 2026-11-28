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
            plan: (host, signal) => client.get(domain(host) + "/plan", signal),
            confirm: (host, options) => client.mutate(domain(host), { confirm: true }, { ...options, method: "PUT" }),
            remove: (host, options) => client.mutate(domain(host), {}, { ...options, method: "DELETE" }),
        },
    };
}
