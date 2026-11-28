import { machine } from "./index.js";
const backupPath = (id) => machine(id) + "/backups";
const backupItem = (id, backup) => backupPath(id) + "/" + encodeURIComponent(backup);
async function binding(client, id, options) {
    const current = options.revision === undefined || options.generation === undefined
        ? await client.getMachine(id, options.signal) : undefined;
    return { revision: options.revision ?? current?.revision, expected_generation: options.generation ?? current?.binding_generation };
}
export class MachineBackupsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    list(id, signal) { return this.client.pages(backupPath(id), 100, signal); }
    get(id, backup, signal) { return this.client.get(backupItem(id, backup), signal); }
    scheduleGet(id, signal) {
        return this.client.get(backupPath(id) + "/schedule", signal);
    }
    scheduleSet(id, schedule, options) {
        return this.client.mutate(backupPath(id) + "/schedule", schedule, { ...options, method: "PUT" });
    }
    scheduleClear(id, options) {
        return this.client.mutate(backupPath(id) + "/schedule", {}, { ...options, method: "DELETE" });
    }
    async trigger(id, options = {}) {
        const { revision, expected_generation } = await binding(this.client, id, options);
        return this.client.mutate(backupPath(id), { expected_generation, kind: options.kind }, { ...options, revision });
    }
    async delete(id, backup, options = {}) {
        const revision = options.revision ?? (await this.get(id, backup, options.signal)).revision;
        return this.client.mutate(backupItem(id, backup), {}, { ...options, method: "DELETE", revision });
    }
    async restore(id, backup, options) {
        const { revision, expected_generation } = await binding(this.client, id, options);
        return this.client.mutate(backupItem(id, backup) + "/restore", {
            confirm: options.confirm, expected_generation,
        }, { ...options, revision });
    }
}
export class MachineStorageResource {
    client;
    constructor(client) {
        this.client = client;
    }
    get(id, signal) {
        return this.client.get(machine(id) + "/storage", signal);
    }
    async configure(id, body, options = {}) {
        const { revision, expected_generation } = await binding(this.client, id, options);
        return this.client.mutate(machine(id) + "/storage", {
            ...body, expected_generation,
        }, { ...options, method: "PUT", revision });
    }
}
