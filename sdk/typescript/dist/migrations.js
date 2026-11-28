import { machine } from "./index.js";
export class MigrationsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    async start(id, request, options = {}) {
        const revision = options.revision ?? (await this.client.getMachine(id, options.signal)).revision;
        return this.client.mutate(machine(id) + "/migrations", { ...request, mode: request.mode ?? "cold" }, { ...options, method: "POST", revision });
    }
    get(id, migrationId, signal) {
        return this.client.get(machine(id) + "/migrations/" + encodeURIComponent(migrationId), signal);
    }
    cancel(migrationId, options) {
        return this.client.operations.cancel(migrationId, options);
    }
    reconcile(migrationId, options) {
        return this.client.operations.reconcile(migrationId, options);
    }
}
