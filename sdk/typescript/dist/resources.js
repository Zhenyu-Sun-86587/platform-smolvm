import { machine, task } from "./index.js";
import { guestTargetHeader } from "./transport.js";
import { PlatformError } from "./errors.js";
import { checkedInteger, decodeBytes, observeUntil, query } from "./streaming.js";
import { MachineSpecsResource, machineLabelQuery } from "./machine-spec.js";
import { suggestMachineName } from "./machine-name.js";
import { guestSelfDeleteHeaders } from "./guest-self-delete.js";
export class MachinesResource {
    client;
    spec;
    constructor(client) {
        this.client = client;
        this.spec = new MachineSpecsResource(client);
    }
    get files() { return this.client.files; }
    get fs() { return this.client.fs; }
    get backups() { return this.client.machineBackups; }
    get storage() { return this.client.machineStorage; }
    get tasks() { return this.client.tasks; }
    get execs() { return this.client.execs; }
    get agents() { return this.client.agents; }
    get automations() { return this.client.automations; }
    get computer() { return this.client.computer; }
    get ingress() { return this.client.ingress; }
    get ports() { return this.client.ports; }
    get proxies() { return this.client.proxies; }
    get domains() { return this.client.domains; }
    get networks() { return this.client.networks; }
    get migrations() { return this.client.migrations; }
    get checkpoints() { return this.client.snapshots; }
    suggestName(existingNames) { return suggestMachineName(existingNames); }
    usage(id, signal) { return this.client.getMachineMetrics(id, signal); }
    resources(id, signal) { return this.client.getMachineResources(id, signal); }
    getEgressAllow(id, signal) { return this.networks.getEgressAllowlist(id, signal); }
    async setEgressAllow(id, entries, options) {
        const revision = options?.revision ?? (await this.getEgressAllow(id, options?.signal)).revision;
        return this.networks.setEgressAllowlist(id, entries, { ...options, revision });
    }
    resize(id, patch, options) {
        return this.client.configureResources(id, patch, options);
    }
    rename(id, name, options) {
        return this.client.renameMachine(id, name, options);
    }
    clone(id, childName, options) {
        return this.client.clone(id, childName, options);
    }
    waitReady(id, options) {
        return observeUntil("machine readiness", id, (signal, previous) => this.client.get(query(machine(id) + "/wait", options?.onUpdate
            ? { until: "change", after_revision: previous ? String(previous.readiness_revision) : "0" } : { until: "ready" }), signal), value => value.ready, options, true);
    }
    /** Wait for the platform to verify Exec on the current boot. */
    waitExecReady(id, options) {
        return this.waitForAccess(id, "exec", options);
    }
    /** Wait for the platform to verify SSH on the current boot. */
    waitSSHReady(id, options) {
        return this.waitForAccess(id, "ssh", options);
    }
    /** Wait until the server verifies a capability on the current machine binding. */
    waitCapability(id, capability, options) {
        return observeUntil("machine capability", id, signal => this.client.get(query(machine(id) + "/wait", { until: "capability", capability }), signal), () => true, options, true);
    }
    waitForAccess(id, until, options) {
        return observeUntil(`machine ${until} readiness`, id, signal => this.client.get(query(machine(id) + "/wait", { until }), signal), () => true, options, true);
    }
    lifecycle(id, signal) { return this.client.getLifecycleStatus(id, signal); }
    setAutoSuspendTimeout(id, seconds, options) {
        checkedInteger(seconds, "seconds", 0, 31536000);
        return this.client.updateLifecyclePolicy(id, { auto_standby: seconds > 0, standby_after_seconds: seconds }, options);
    }
    setAutoHibernateTimeout(id, seconds, options) {
        checkedInteger(seconds, "seconds", 0, 31536000);
        return this.client.updateLifecyclePolicy(id, { auto_hibernate: seconds > 0, hibernate_after_seconds: seconds }, options);
    }
    setIdleIgnoreOutbound(id, enabled, options) {
        return this.client.updateLifecyclePolicy(id, { activity: { protect_outbound_connections: !enabled } }, options);
    }
    setDeleteAfter(id, rule, expected, options) {
        return this.spec.apply(id, { delete_after: rule }, expected, options);
    }
    setSSH(id, enabled, options) {
        return this.ingress.configure(id, { ssh_enabled: enabled }, options);
    }
    setBotProtection(id, mode, options) {
        return this.ingress.configure(id, { bot_protection: mode }, options);
    }
    /** Discover the create fields for a System template. Remote Workers use platform placement. */
    async systemPlacement(signal) {
        let local;
        for await (const profile of this.client.listRuntimeProfiles(signal)) {
            const boot = profile.capabilities?.["boot.system"];
            if (!profile.runtime_instance_id || !(boot?.supported || boot?.status === "supported"))
                continue;
            if (profile.worker_id && profile.worker_id !== "local-worker") {
                return { boot_mode: "system", placement: { mode: "auto" } };
            }
            local ??= profile.runtime_instance_id;
        }
        if (local)
            return { boot_mode: "system", runtime_instance_id: local };
        throw new Error("No registered runtime supports boot.system");
    }
    async *logs(id, options = {}) {
        const path = machine(id) + "/console";
        const { follow, signal } = options;
        let { incarnation = "", after = 0 } = options;
        checkedInteger(after, "after");
        if (follow) {
            const response = await this.client.response(query(path, { incarnation, after: String(after), follow: "true" }), { signal });
            if (!response.body)
                throw new TypeError("Machine console stream has no body");
            const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
            let buffered = "";
            try {
                for (;;) {
                    const { done, value } = await reader.read();
                    if (done)
                        return;
                    buffered += value;
                    for (let newline = buffered.indexOf("\n"); newline >= 0; newline = buffered.indexOf("\n")) {
                        const page = JSON.parse(buffered.slice(0, newline));
                        buffered = buffered.slice(newline + 1);
                        if (page.data)
                            yield decodeBytes(page.data);
                    }
                }
            }
            finally {
                await reader.cancel().catch(() => undefined);
                reader.releaseLock();
            }
        }
        for (;;) {
            const page = await this.client.get(query(path, { incarnation, after: String(after) }), signal);
            if (page.data)
                yield decodeBytes(page.data);
            if (!page.more)
                return;
            incarnation = page.incarnation;
            after = page.next;
        }
    }
    async suggestAvailableName(signal) {
        return (await this.client.get("machines/suggest-name", signal)).name;
    }
    create(spec, options) { return this.client.createMachine(spec, options); }
    get(id, signal) { return this.client.getMachine(id, signal); }
    list(options = {}) {
        const { labels = [], limit = 100, signal } = "aborted" in options ? { signal: options } : options;
        return this.client.pages(machineLabelQuery(labels), limit, signal);
    }
    listPage({ labels = [], ...options } = {}) {
        return this.client.page(machineLabelQuery(labels), options);
    }
    getLabels(id, signal) { return this.spec.getLabels(id, signal); }
    addLabels(id, labels, expected, options) {
        return this.spec.updateLabels(id, { set: labels }, expected, options);
    }
    removeLabels(id, keys, expected, options) {
        return this.spec.updateLabels(id, { remove: keys }, expected, options);
    }
    power(id, action, options) {
        return this.client.changePower(id, action, options);
    }
    reboot(id, options) {
        return this.client.changePower(id, "reboot", options);
    }
    delete(id, options) { return this.client.deleteMachine(id, options); }
    fork(id, name, options) {
        return this.client.fork(id, name, options);
    }
    forkBatch(id, spec, options) {
        return this.client.forkBatch(id, spec, options);
    }
}
export class OperationsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    get(id, signal) { return this.client.getOperation(id, signal); }
    async guestSelfDelete(receipt, signal) {
        const response = await this.client.response(machine(receipt.machine_id) + "/guest-self-delete-operation", {
            headers: guestSelfDeleteHeaders(receipt), signal,
        });
        return response.json();
    }
    list(signal) { return this.client.pages("operations", 100, signal); }
    listPage(options) { return this.client.page("operations", options); }
    wait(id, options) { return this.client.waitOperation(id, options); }
    waitSuccess(id, options) {
        return this.client.waitOperationSuccess(id, options);
    }
    cancel(id, options) { return this.client.cancelOperation(id, options); }
    reconcile(id, options) {
        return this.client.mutate("operations/" + encodeURIComponent(id) + "/reconcile", {}, { ...options, method: "POST" });
    }
}
const taskFinished = new Set(["succeeded", "failed", "cancelled", "interrupted"]);
async function* outputPages(cursor, read, complete, stop) {
    for (;;) {
        const page = await read(cursor);
        const done = complete(page);
        if (page.next !== cursor || page.gap || done)
            yield page;
        if (done || stop(page, cursor))
            return;
        cursor = page.next;
    }
}
export class TasksResource {
    client;
    constructor(client) {
        this.client = client;
    }
    start(id, spec, options) { return this.client.startTask(id, spec, options); }
    get(id, signal) { return this.client.getTask(id, signal); }
    list(id, signal) { return this.client.pages(machine(id) + "/tasks", 100, signal); }
    listPage(id, options) { return this.client.page(machine(id) + "/tasks", options); }
    wait(id, options) {
        return observeUntil("task", id, (signal, prior) => this.client.get(prior ? query(task(id), { after_state: prior.state }) : task(id), signal, options?.machineId ? { [guestTargetHeader]: options.machineId } : undefined), value => taskFinished.has(value.state), options, true);
    }
    cancel(id, graceSeconds = 5, options) {
        return this.client.cancelTask(id, graceSeconds, options);
    }
    async readOutput(id, { stream = "stdout", offset = 0, limit = 65536, wait, signal, machineId } = {}) {
        const output = await this.client.get(query(task(id) + "/output", {
            ...(wait && { wait: "true" }), stream, offset: String(checkedInteger(offset, "offset")), limit: String(checkedInteger(limit, "limit", 1, 65536)),
        }), signal, machineId ? { [guestTargetHeader]: machineId } : undefined);
        const { data_base64, ...metadata } = output;
        const bytes = decodeBytes(data_base64);
        if (!Number.isSafeInteger(output.next) || output.next < offset || (bytes.length && output.next === offset)) {
            throw new Error("Invalid task output cursor");
        }
        return { ...metadata, bytes };
    }
    output(id, options = {}) {
        return outputPages(options.offset ?? 0, offset => this.readOutput(id, { wait: true, ...options, offset }), page => page.complete, page => options.wait === false && !page.bytes.length);
    }
}
export class ExecsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    start(id, spec, options) { return this.client.startExec(id, spec, options); }
    async run(id, spec, { timeoutMs, onUpdate, ...options } = {}) {
        const started = await this.start(id, { ...spec, foreground: true }, options);
        return started.done ? started : this.wait(started.exec_id, { timeoutMs, onUpdate, signal: options.signal, foreground: true });
    }
    get(id, signal) { return this.client.get("execs/" + encodeURIComponent(id), signal); }
    list(id, signal) { return this.client.pages(machine(id) + "/execs", 100, signal); }
    listPage(id, options) { return this.client.page(machine(id) + "/execs", options); }
    wait(id, options) {
        const path = "execs/" + encodeURIComponent(id) + (options?.foreground ? "?foreground=true" : "");
        return observeUntil("exec", id, (signal, prior) => this.client.get(prior ? query(path, { after_state: prior.state }) : path, signal), value => value.done, options, true);
    }
    terminate(id, signal) { return this.client.terminateExec(id, signal); }
    async readOutput(id, { cursor = 0, limit = 65536, wait, signal } = {}) {
        const view = await this.client.get(query("execs/" + encodeURIComponent(id) + "/output", {
            ...(wait && { wait: "true" }), cursor: String(checkedInteger(cursor, "cursor")), limit: String(checkedInteger(limit, "limit", 1, 512 << 10)),
        }), signal);
        if (!Number.isSafeInteger(view.next) || view.next < cursor || (view.output.length && view.next === cursor)) {
            throw new Error("Invalid exec output cursor");
        }
        return {
            ...view,
            output: view.output.map(({ data, ...frame }) => ({ ...frame, bytes: decodeBytes(data) })),
        };
    }
    output(id, options = {}) {
        return outputPages(options.cursor ?? 0, cursor => this.readOutput(id, { wait: true, ...options, cursor }), page => page.done && page.next >= page.end, (page, cursor) => options.wait === false && page.next === cursor);
    }
    attach(id, signal, { foreground = false } = {}) {
        const path = "execs/" + encodeURIComponent(id);
        return this.client.browserSocket(path + "/attach" + (foreground ? "?foreground=true" : ""), path + "/attach-ticket", "sandbox.terminal.v1", signal);
    }
}
const maxFileSkip = 16 << 20;
const maxFileRead = 1 << 20;
export const maxUploadBytes = 64 << 20;
function fileEndpoint(id, path) { return query(machine(id) + "/files", { path }); }
export class FilesResource {
    client;
    constructor(client) {
        this.client = client;
    }
    mkdir = (...args) => this.client.fs.mkdir(...args);
    rename = (...args) => this.client.fs.rename(...args);
    delete = (...args) => this.client.fs.remove(...args);
    copy = (...args) => this.client.fs.copy(...args);
    get v2() { return this.client.fs; }
    list(id, path, signal) { return this.client.listFiles(id, path, signal); }
    listPage(id, path, options) {
        const endpoint = machine(id) + "/files/list";
        return this.client.page(path === undefined ? endpoint : query(endpoint, { path }), options);
    }
    download(id, path, signal) { return this.client.downloadFile(id, path, signal); }
    upload(id, path, data, options) {
        if (data instanceof Blob && data.size > maxUploadBytes)
            throw new RangeError("File uploads are limited to 64 MiB");
        return this.client.upload(fileEndpoint(id, path), data instanceof Blob ? data : limitUpload(data), options);
    }
    async read(id, path, { offset = 0, length = 65536, signal } = {}) {
        checkedInteger(offset, "offset", 0, Number.MAX_SAFE_INTEGER - maxFileRead);
        checkedInteger(length, "length", 1, maxFileRead);
        const last = offset + length - 1;
        const headers = new Headers({ Range: `bytes=${offset}-${last}` });
        const response = await this.client.response(fileEndpoint(id, path), { headers, signal });
        const reader = response.body?.getReader();
        try {
            let skip = offset;
            let total;
            const source = response.status === 206 ? "http-range" : "live-stream";
            if (source === "http-range") {
                const range = /^bytes (\d+)-(\d+)\/(\d+|\*)$/.exec(response.headers.get("Content-Range") ?? "");
                if (!range || Number(range[1]) !== offset || Number(range[2]) < offset || Number(range[2]) > last) {
                    throw new Error("Invalid file Content-Range");
                }
                total = range[3] === "*" ? undefined : checkedInteger(Number(range[3]), "file size", Number(range[2]) + 1);
                length = Number(range[2]) - offset + 1;
                skip = 0;
            }
            else if (skip > maxFileSkip) {
                throw new PlatformError(0, {
                    code: "CAPABILITY_UNSUPPORTED", capability: "files.range",
                    message: "The live file endpoint supports local offsets up to 16 MiB",
                });
            }
            const bytes = new Uint8Array(length);
            let used = 0;
            let complete = !reader;
            while (reader && used < length) {
                const next = await reader.read();
                if (next.done) {
                    if (source === "http-range")
                        throw new Error("File range ended before all declared bytes arrived");
                    complete = true;
                    break;
                }
                const start = Math.min(skip, next.value.length);
                skip -= start;
                const selected = next.value.subarray(start, start + length - used);
                bytes.set(selected, used);
                used += selected.length;
                const hasRemainder = start + selected.length < next.value.length;
                if (hasRemainder && source === "http-range")
                    throw new Error("File response exceeded the declared Content-Range");
                if (hasRemainder) {
                    return { offset, nextOffset: offset + used, complete: false, bytes, source };
                }
            }
            if (source === "http-range" && used !== length) {
                throw new Error("File range ended before all declared bytes arrived");
            }
            if (source === "live-stream" && reader && used === length && !complete) {
                complete = (await reader.read()).done;
            }
            const nextOffset = offset + used;
            return { offset, nextOffset, complete: complete || nextOffset === total, bytes: bytes.subarray(0, used), source };
        }
        finally {
            if (reader) {
                await reader.cancel().catch(() => { });
                reader.releaseLock();
            }
        }
    }
}
function limitUpload(source) {
    let size = 0;
    return source.pipeThrough(new TransformStream({
        transform(chunk, writer) {
            size += chunk.byteLength;
            if (size > maxUploadBytes)
                throw new RangeError("File uploads are limited to 64 MiB");
            writer.enqueue(chunk);
        },
    }));
}
