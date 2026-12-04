import { MachineSpecBuilder } from "./machine-spec.js";
export class SnapshotVersionsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    list(machineId, signal) {
        return this.client.pages(machineId ? "machines/" + encodeURIComponent(machineId) + "/snapshots" : "snapshots", 100, signal);
    }
    get(id, signal) {
        return this.client.get("snapshots/" + encodeURIComponent(id), signal);
    }
    async delete(id, options = {}) {
        const revision = options.revision ?? (await this.get(id, options.signal)).revision;
        return this.client.mutate("snapshots/" + encodeURIComponent(id), {}, { ...options, method: "DELETE", revision });
    }
    versions(name, signal) {
        return this.client.get("snapshot-names/" + encodeURIComponent(name) + "/versions", signal);
    }
    async setCurrentVersion(name, version, options = {}) {
        const revision = options.revision ?? (await this.versions(name, options.signal)).alias_revision;
        return this.client.mutate("snapshot-names/" + encodeURIComponent(name) + "/current", { snapshot_version: version }, { ...options, revision });
    }
    async create(id, name, { staged, captureMode = "vm", purpose = "clone", label, aliasRevision, managedAutomations, ...options } = {}) {
        const machine = options.revision === undefined || options.generation === undefined
            ? await this.client.getMachine(id, options.signal) : undefined;
        return this.client.mutate("machines/" + encodeURIComponent(id) + "/snapshots", {
            name, staged, capture_mode: captureMode, purpose, label, expected_alias_revision: aliasRevision,
            managed_automations: managedAutomations,
            expected_generation: options.generation ?? machine?.binding_generation,
        }, { ...options, revision: options.revision ?? machine?.revision });
    }
    restore(from, name, { volumeRestorePolicy, managedAutomations, isolated, spec, ...options } = {}) {
        return this.client.mutate("restores", { from_snapshot: from, name, volume_restore_policy: volumeRestorePolicy,
            managed_automations: managedAutomations, isolated, spec: spec instanceof MachineSpecBuilder ? spec.build() : spec }, options);
    }
    capture = (...args) => this.client.capture(...args);
    checkpoint = (...args) => this.client.checkpoint(...args);
    archive(id, options) { return this.transferSnapshot(id, "archive", options); }
    unarchive(id, options) { return this.transferSnapshot(id, "unarchive", options); }
    async transferSnapshot(id, direction, options = {}) {
        const revision = options.revision ?? (await this.client.getSnapshot(id, options.signal)).revision;
        return this.client.mutate("snapshots/" + encodeURIComponent(id) + "/" + direction, {}, { ...options, revision });
    }
    transfer(operationId, signal) {
        return this.client.get("operations/" + encodeURIComponent(operationId) + "/snapshot-transfer", signal);
    }
}
