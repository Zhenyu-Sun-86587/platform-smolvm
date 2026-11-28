import { machine } from "./index.js";
import { checkedInteger, decodeBytes, observeUntil, query } from "./streaming.js";
const jobs = "automations";
const job = (id) => jobs + "/" + encodeURIComponent(id);
const run = (id) => "automation-runs/" + encodeURIComponent(id);
export class AutomationsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    async start(id, spec, options = {}) {
        const current = options.revision === undefined || options.generation === undefined
            ? await this.client.getMachine(id, options.signal) : undefined;
        const intent = options.intent ?? await this.client.intent(options.signal);
        return this.client.mutate(machine(id) + "/automations/run", {
            ...spec, request_id: spec.request_id ?? intent.key,
            expected_generation: options.generation ?? current?.binding_generation,
        }, { ...options, intent, method: "POST", revision: options.revision ?? current?.revision });
    }
    byRequest(machineId, requestId, signal) {
        return this.client.get(machine(machineId) + "/automation-runs/by-request/" +
            encodeURIComponent(requestId), signal);
    }
    getRun(id, signal) { return this.client.get(run(id), signal); }
    run(id, signal) { return this.getRun(id, signal); }
    waitRun(id, options) {
        return observeUntil("automation run", id, signal => this.getRun(id, signal), value => !["queued", "running"].includes(value.state), options);
    }
    list(machineId, signal) {
        return this.client.pages(this.jobsPath(machineId), 100, signal);
    }
    listPage(machineId, options) {
        return this.client.page(this.jobsPath(machineId), options);
    }
    get(id, signal) { return this.client.get(job(id), signal); }
    async deliveries(id, signal) {
        return (await this.client.get(job(id) + "/deliveries", signal)).items;
    }
    async restart(id, options = {}) {
        const revision = options.revision ??
            (await this.client.getMachine((await this.get(id, options.signal)).machine_id, options.signal)).revision;
        return this.client.mutate(job(id) + "/restart", {}, { ...options, method: "POST", revision });
    }
    stop(id, options) {
        return this.client.mutate(job(id) + "/stop", {}, { ...options, method: "POST" });
    }
    remove(id, options) {
        return this.client.mutate(job(id), {}, { ...options, method: "DELETE" });
    }
    description(id, signal) {
        return this.client.get(job(id) + "/description", signal);
    }
    async descriptions(ids, signal) {
        if (ids.length > 24)
            throw new RangeError("At most 24 jobs can be requested");
        const query = new URLSearchParams();
        ids.forEach(id => query.append("job", id));
        return (await this.client.get("automation-descriptions?" + query, signal)).items;
    }
    rename(id, name, options) {
        return this.client.mutate(job(id) + "/description/name", { name }, { ...options, method: "PUT" });
    }
    runLogs(id, options) { return this.logs(run(id), options); }
    jobLogs(id, options) { return this.logs(job(id), options); }
    jobsPath(machineId) {
        return machineId === undefined ? jobs : query(jobs, { machine_id: machineId });
    }
    async logs(path, { stream = "stdout", offset = 0, limit = 65536, generation, taskId, signal } = {}) {
        const response = await this.client.get(query(path + "/logs", {
            stream,
            offset: String(checkedInteger(offset, "offset")),
            limit: String(checkedInteger(limit, "limit", 1, 65536)),
            ...(generation === undefined ? {} : { generation: String(checkedInteger(generation, "generation", 1)) }),
            ...(taskId === undefined ? {} : { task_id: taskId }),
        }), signal);
        const { data_base64, ...metadata } = response;
        return { ...metadata, bytes: decodeBytes(data_base64) };
    }
}
