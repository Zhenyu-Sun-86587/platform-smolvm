import { machine } from "./index.js";
const machineEnvironment = (id) => machine(id) + "/environment";
export class EnvironmentResource {
    client;
    constructor(client) {
        this.client = client;
    }
    catalog(signal) { return this.client.get("environment", signal); }
    machine(id, signal) {
        return this.client.get(machineEnvironment(id), signal);
    }
    configure(id, spec, options) {
        return this.client.mutate(machineEnvironment(id), spec, { ...options, method: "PUT" });
    }
    hostBoundTrust(id, signal) {
        return this.client.get(machineEnvironment(id) + "/host-bound-trust", signal);
    }
    installHostBoundTrust(id, executionEpoch, options) {
        return this.client.mutate(machineEnvironment(id) + "/host-bound-trust", { install_ca: true, expected_execution_epoch: executionEpoch }, { ...options, method: "POST" });
    }
}
export class EnvironmentEntriesResource {
    client;
    kind;
    constructor(client, kind) {
        this.client = client;
        this.kind = kind;
    }
    async list(signal) {
        const catalog = await this.client.environment.catalog(signal);
        return { ...catalog, items: catalog.items.filter(item => item.kind === this.kind) };
    }
    set(scope, name, value, options) {
        const { version, intent, revision, signal, method: _, ...hostBound } = options;
        return this.client.mutate(this.path(scope, name), { ...hostBound, value, version }, { intent, revision, signal, method: "PUT" });
    }
    remove(scope, name, { version, ...options }) {
        return this.client.mutate(this.path(scope, name), { version }, { ...options, method: "DELETE" });
    }
    move(scope, name, target, { version, ...options }) {
        return this.client.mutate(this.path(scope, name) + "/move", { scope: target, version }, { ...options, method: "POST" });
    }
    path(scope, name) {
        return "environment/" + this.kind + "/" + encodeURIComponent(scope) + "/" + encodeURIComponent(name);
    }
}
