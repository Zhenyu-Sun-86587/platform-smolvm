import { PlatformError } from "./errors.js";
/** Builds creation Specs. Every call allocates a new builder, and build returns a detached value. */
export class MachineSpecBuilder {
    #spec;
    constructor(initial = {}) {
        this.#spec = structuredClone({ ...initial, version: initial.version ?? 1 });
    }
    build() { return structuredClone(this.#spec); }
    withBase(base) {
        if (this.#spec.base !== undefined && this.#spec.base !== base) {
            throw new Error("Spec base is already set");
        }
        return new MachineSpecBuilder({ ...this.#spec, base });
    }
    withSize(size) {
        const next = { ...this.#spec.size };
        for (const key of Object.keys(size)) {
            const requested = size[key];
            if (requested === undefined)
                continue;
            if (next[key] !== undefined && next[key] !== requested) {
                throw new Error(`Spec size.${key} is already set`);
            }
            next[key] = requested;
        }
        return new MachineSpecBuilder({ ...this.#spec, size: next });
    }
    withEnv(env) {
        return new MachineSpecBuilder({ ...this.#spec, env: { ...this.#spec.env, ...env } });
    }
    withSecrets(secrets) {
        return new MachineSpecBuilder({ ...this.#spec, secrets: { ...this.#spec.secrets, ...secrets } });
    }
    withLabels(labels) {
        return new MachineSpecBuilder({ ...this.#spec, labels: { ...this.#spec.labels, ...labels } });
    }
    isolated(enabled = true) {
        return new MachineSpecBuilder({ ...this.#spec, isolated: enabled });
    }
    withConnections(connections) {
        return new MachineSpecBuilder({ ...this.#spec, connections: { ...this.#spec.connections, ...connections } });
    }
    withAgents(...agents) {
        return new MachineSpecBuilder({ ...this.#spec, agents: [...new Set([...(this.#spec.agents ?? []), ...agents])] });
    }
    withNetworks(...networks) {
        return new MachineSpecBuilder({ ...this.#spec,
            networks: [...new Set([...(this.#spec.networks ?? []), ...networks].map(network => network.toLowerCase()))],
        });
    }
    withPackages(...packages) {
        return new MachineSpecBuilder({ ...this.#spec, packages: [...new Set([...(this.#spec.packages ?? []), ...packages])] });
    }
    withDeleteAfter(rule) {
        return new MachineSpecBuilder({ ...this.#spec, delete_after: rule });
    }
    withSettings(settings) {
        return new MachineSpecBuilder({ ...this.#spec, ...settings });
    }
}
export const machineSpecPath = (id) => `machines/${encodeURIComponent(id)}/spec`;
const labelPath = (id) => `machines/${encodeURIComponent(id)}/labels`;
export function machineLabelQuery(selectors) {
    const query = new URLSearchParams();
    for (const selector of selectors)
        query.append("label", selector);
    return selectors.length ? "machines?" + query.toString() : "machines";
}
export class MachineSpecsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    get(id, signal) {
        return this.client.get(machineSpecPath(id), signal);
    }
    create(machine, spec, options) {
        return this.client.mutate("machines", { ...machine, spec: spec instanceof MachineSpecBuilder ? spec.build() : spec }, { ...options, method: "POST" });
    }
    async plan(id, patch, expected, signal) {
        const response = await this.client.response(machineSpecPath(id) + "/plan", {
            method: "POST", headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ patch, ...expected }), signal,
        });
        return response.json();
    }
    apply(id, patch, expected, options) {
        return this.client.mutate(machineSpecPath(id), { patch, ...expected }, { ...options, method: "PATCH" });
    }
    /**
     * Recheck the current Spec and retry revision conflicts, with at most three attempts.
     * The transform can run more than once. Keep it free of external writes and other side effects.
     */
    async update(id, transform, options) {
        for (let attempt = 1;; attempt++) {
            const current = await this.get(id, options?.signal);
            const patch = transform(current.current);
            try {
                return await this.apply(id, patch, { expected_revision: current.revision }, options);
            }
            catch (error) {
                if (attempt === 3 || !(error instanceof PlatformError) || error.code !== "REVISION_CONFLICT")
                    throw error;
            }
        }
    }
    async validateYAML(yaml, mode, signal) {
        const response = await this.client.response("machine-spec/yaml?" + new URLSearchParams({ mode }), {
            method: "POST", headers: { "Content-Type": "application/yaml" }, body: yaml, signal,
        });
        return response.json();
    }
    exportYAML(id, view = "current", signal) {
        return this.client.response(machineSpecPath(id) + "/yaml?" + new URLSearchParams({ view }), { signal });
    }
    retryPackage(id, index, options) {
        return this.client.mutate(machineSpecPath(id) + "/packages/retry", { index }, { ...options, method: "POST" });
    }
    getLabels(id, signal) {
        return this.client.get(labelPath(id), signal);
    }
    updateLabels(id, labels, expected, options) {
        return this.client.mutate(labelPath(id), { ...labels, ...expected }, { ...options, method: "PATCH" });
    }
    listByLabels(selectors, { limit = 100, signal } = {}) {
        return this.client.pages(machineLabelQuery(selectors), limit, signal);
    }
    listPageByLabels(selectors, options) {
        return this.client.page(machineLabelQuery(selectors), options);
    }
}
