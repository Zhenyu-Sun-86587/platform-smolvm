import { PlatformError } from "./errors.js";
import { observeUntil, query } from "./streaming.js";
const base = "integrations/composio";
const segment = encodeURIComponent;
const connectionPath = (id) => base + "/connections/" + segment(id);
const bindingPath = (machine) => base + "/machines/" + segment(machine) + "/bindings";
const executionPath = (id) => base + "/executions/" + segment(id);
export class ComposioToolError extends Error {
    execution;
    constructor(execution) {
        super(execution.code ?? (execution.state === "completed" ? "COMPOSIO_RECEIPT_ONLY" : "COMPOSIO_TOOL_" + execution.state.toUpperCase()));
        this.execution = execution;
        this.name = "ComposioToolError";
    }
}
export class ComposioExecutionUnknown extends Error {
    executionId;
    constructor(executionId, cause) {
        super(`The tool outcome is unknown. Query execution ${executionId} before submitting a new call.`, { cause });
        this.executionId = executionId;
        this.name = "ComposioExecutionUnknown";
    }
}
export class ComposioResource {
    client;
    constructor(client) {
        this.client = client;
    }
    async connections(signal) {
        const result = [];
        for await (const item of this.client.pages(base + "/connections", 100, signal))
            result.push(item);
        return result;
    }
    connection(id, signal) { return this.client.get(connectionPath(id), signal); }
    connect(toolkit, alias, options) {
        return this.client.mutate(base + "/connections", { toolkit, alias }, options);
    }
    cancelConnection(id, options) {
        return this.client.mutate(connectionPath(id) + "/cancel", {}, options);
    }
    waitConnection(id, options) {
        return observeUntil("Composio connection", id, signal => this.connection(id, signal), value => value.status !== "pending", options);
    }
    async bindings(machine, signal) {
        return (await this.client.get(bindingPath(machine), signal)).items;
    }
    bind(machine, toolkit, connection, options) {
        return this.client.mutate(bindingPath(machine) + "/" + segment(toolkit), { connection }, { ...options, method: "PUT" });
    }
    catalogue(toolkit, connection, signal) {
        return this.client.get(query(base + "/catalogue", { toolkit, connection }), signal);
    }
    generateTypes(toolkit, connection, signal) {
        return this.catalogueSource(toolkit, connection, "typescript", signal);
    }
    async catalogueSource(toolkit, connection, format, signal) {
        const response = await this.client.response(query(base + "/catalogue", { toolkit, connection, format }), { signal });
        return response.text();
    }
    project(signal) {
        return this.client.get(base + "/project", signal);
    }
    projectUsage(signal) {
        return this.client.get(base + "/project/usage", signal);
    }
    configureProject(config, options) {
        return this.client.mutate(base + "/project", config, { ...options, method: "PUT" });
    }
    setWebhook(url, options) {
        return this.client.mutate(base + "/project/webhook", { url }, { ...options, method: "PUT" });
    }
    execution(id, signal) {
        return this.client.get(executionPath(id), signal);
    }
    providerLog(id, signal) {
        return this.client.get(executionPath(id) + "/provider-log", signal);
    }
    async execute(toolkit, slug, connection, args, options = {}) {
        const { signal } = options;
        const intent = options.intent ?? await this.client.intent(signal);
        signal?.throwIfAborted();
        const path = base + "/tools/" + segment(slug) + "/execute";
        const request = {
            method: "POST", signal, redirect: "error",
            headers: {
                "Content-Type": "application/json",
                "If-Control-Epoch": intent.epoch,
                "Idempotency-Key": intent.key,
            },
            body: JSON.stringify({ toolkit, connection, schema_hash: options.schemaHash, arguments: args }),
        };
        try {
            return await (await this.client.response(path, request)).json();
        }
        catch (error) {
            if (error instanceof PlatformError && error.status < 500 && error.effect !== "unknown")
                throw error;
            throw new ComposioExecutionUnknown(intent.key, error);
        }
    }
    async invoke(toolkit, slug, connection, args, options = {}) {
        const execution = await this.execute(toolkit, slug, connection, args, options);
        if (execution.state === "unknown" || execution.state === "dispatching") {
            throw new ComposioExecutionUnknown(execution.id, new ComposioToolError(execution));
        }
        if (execution.state !== "completed" || execution.code || execution.data === undefined)
            throw new ComposioToolError(execution);
        return { data: execution.data, execution };
    }
}
