import { combineSignals, FetchTransport } from "./transport.js";
import { OperationError, PlatformError, UnknownWriteError, responseError } from "./errors.js";
import { checkedInteger, followEvents, observeUntil, query as withQuery } from "./streaming.js";
import { ExecsResource, FilesResource, MachinesResource, OperationsResource, TasksResource } from "./resources.js";
import { FileSystemResource } from "./files.js";
import { ComputerResource } from "./computer.js";
import { SnapshotVersionsResource } from "./snapshot-versions.js";
import { MachineSpecBuilder } from "./machine-spec.js";
import { MachineBackupsResource, MachineStorageResource } from "./machine-storage.js";
import { AgentSessionsResource } from "./agent-sessions.js";
import { ComposioResource } from "./composio.js";
import { AccountResource } from "./personal-account.js";
import { AutomationsResource } from "./automations.js";
import { CredentialAccountsResource } from "./credential-accounts.js";
import { DevicesResource, GuestGrantsResource } from "./devices.js";
import { EnvironmentEntriesResource, EnvironmentResource } from "./environment.js";
import { DomainsResource, MachineIngressResource, PortsResource } from "./machine-ingress.js";
import { ApiKeysResource, DisksResource, RegionsResource } from "./management-resources.js";
import { MigrationsResource } from "./migrations.js";
import { NetworksResource, ProxiesResource, ServicesResource } from "./networks.js";
export { FilesystemError, MachineFileExistsError, MachineFileNotFoundError, MachineIsADirectoryError, MachineNotADirectoryError, MachinePermissionError, OperationError, PlatformError, UnknownWriteError, WaitTimeoutError } from "./errors.js";
export * from "./resources.js";
export * from "./snapshot-versions.js";
export * from "./machine-storage.js";
export * from "./files.js";
export * from "./agent-sessions.js";
export * from "./composio.js";
export * from "./computer.js";
export * from "./computer-models.js";
export * from "./machine-spec.js";
export * from "./personal-account.js";
export * from "./automations.js";
export * from "./credential-accounts.js";
export * from "./devices.js";
export * from "./environment.js";
export * from "./machine-ingress.js";
export { suggestMachineName } from "./machine-name.js";
export * from "./management-resources.js";
export * from "./migrations.js";
export * from "./networks.js";
export { GuestSelfDeleteUnknownError } from "./guest-self-delete.js";
export const terminalStates = new Set(["succeeded", "failed", "cancelled", "recovery_required"]);
const segment = encodeURIComponent;
export function machine(id) { return "machines/" + segment(id); }
function packetWakeRule(id, source, transport, port) {
    return machine(id) + "/network/wake-rules/" + segment(source) + "/" + transport + "/" + port;
}
export function task(id) { return "tasks/" + segment(id); }
export function snapshot(id) { return "snapshots/" + segment(id); }
export function volume(id) { return "volumes/" + segment(id); }
export function volumeSnapshot(id) { return "volume-snapshots/" + segment(id); }
export function service(id) { return "services/" + segment(id); }
export function operation(id) { return "operations/" + segment(id); }
export class Client {
    token;
    clientOptions;
    base;
    transport;
    csrf;
    machines = new MachinesResource(this);
    composio = new ComposioResource(this);
    computer = new ComputerResource(this);
    account = new AccountResource(this);
    automations = new AutomationsResource(this);
    credentialAccounts = new CredentialAccountsResource(this);
    devices = new DevicesResource(this);
    guestGrants = new GuestGrantsResource(this);
    machineTokens = this.guestGrants;
    apiKeys = new ApiKeysResource(this);
    environment = new EnvironmentResource(this);
    env = new EnvironmentEntriesResource(this, "env");
    secrets = new EnvironmentEntriesResource(this, "secret");
    regions = new RegionsResource(this);
    ingress = new MachineIngressResource(this);
    ports = new PortsResource(this);
    domains = new DomainsResource(this);
    networks = new NetworksResource(this);
    services = new ServicesResource(this);
    proxies = new ProxiesResource(this);
    migrations = new MigrationsResource(this);
    disks = new DisksResource(this);
    volumes = this.disks;
    integrations = this.composio;
    operations = new OperationsResource(this);
    tasks = new TasksResource(this);
    execs = new ExecsResource(this);
    files = new FilesResource(this);
    fs = new FileSystemResource(this);
    snapshots = new SnapshotVersionsResource(this);
    machineBackups = new MachineBackupsResource(this);
    machineStorage = new MachineStorageResource(this);
    agents = new AgentSessionsResource(this);
    constructor(url, token, clientOptions = {}) {
        this.token = token;
        this.clientOptions = clientOptions;
        this.base = new URL(url.replace(/\/$/, "") + "/v1/");
        this.transport = new FetchTransport(clientOptions);
    }
    close() { this.transport.close(); }
    /** Scope calls from the returned client without changing any device's selection. */
    withOrganization(organization) {
        return this.copySession(new Client(this.base.origin, this.token, { ...this.clientOptions, organization }));
    }
    copySession(client) {
        client.csrf = this.csrf;
        return client;
    }
    listOrganizations(signal) { return this.pages("organizations", 100, signal); }
    selectOrganization(organization, signal) {
        return this.json("organizations/current", {
            method: "PUT", signal, headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ organization_id: organization }),
        });
    }
    acceptOrganizationInvitation(token, password) {
        return this.json("auth/organization-invitations/accept", {
            method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ token, password }),
        });
    }
    setMachineVisibility(id, visibility, options) {
        return this.mutate(machine(id) + "/visibility", { visibility }, { ...options, method: "PATCH" });
    }
    url(path) {
        const pathname = path.split("?")[0];
        if (!pathname || pathname.startsWith("/") || /[:\\]/.test(pathname) ||
            pathname.split("/").some(part => [".", ".."].includes(decodeURIComponent(part)))) {
            throw new Error("Expected a relative API path");
        }
        const url = new URL(path, this.base);
        if (url.origin !== this.base.origin || !url.pathname.startsWith(this.base.pathname)) {
            throw new Error("Expected a relative API path");
        }
        return url;
    }
    async response(path, init = {}) {
        const headers = new Headers(init.headers);
        if (this.clientOptions.organization && !headers.has("X-Sandbox-Organization"))
            headers.set("X-Sandbox-Organization", this.clientOptions.organization);
        if (this.token)
            headers.set("Authorization", `Bearer ${this.token}`);
        if (this.csrf && !["GET", "HEAD"].includes(init.method ?? "GET")) {
            headers.set("X-CSRF-Token", this.csrf);
        }
        const url = this.url(path);
        const response = await this.transport.fetch(url, { ...init, credentials: "same-origin", headers });
        if (!response.ok) {
            const doc = await response.json().catch(() => ({}));
            const detail = doc?.error && typeof doc.error === "object" ? doc.error : {};
            throw responseError(response.status, detail, url, init);
        }
        return response;
    }
    async json(path, init) {
        const response = await this.response(path, init);
        if (response.status === 204)
            return undefined;
        return response.json();
    }
    get(path, signal, headers) { return this.json(path, { signal, headers }); }
    async control(signal) {
        const control = await this.get("control", signal);
        this.csrf = control.csrf_token;
        return control;
    }
    async login(username, password) {
        const login = await this.json("auth/login", {
            method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ username, password })
        });
        this.csrf = login.csrf_token;
        return login;
    }
    async logout() {
        const response = await this.response("auth/logout", { method: "POST" });
        await response.body?.cancel();
        this.csrf = undefined;
    }
    async intent(signal) {
        const control = await this.control(signal);
        return { epoch: control.control_epoch, key: crypto.randomUUID() };
    }
    async write(path, method, body, headers, options) {
        this.url(path);
        const intent = options.intent ? { ...options.intent } : await this.intent(options.signal);
        headers.set("If-Control-Epoch", intent.epoch);
        headers.set("Idempotency-Key", intent.key);
        if (options.revision !== undefined)
            headers.set("If-Match", `"${options.revision}"`);
        options.signal?.throwIfAborted();
        const init = { method, headers, body, signal: options.signal };
        if (body instanceof ReadableStream)
            init.duplex = "half";
        const revision = options.revision;
        let response;
        try {
            response = await this.response(path, init);
            if (response.status === 204)
                return undefined;
            return await response.json();
        }
        catch (error) {
            if (!(error instanceof PlatformError) || error.effect === "unknown" || error.code === "OUTCOME_UNKNOWN" ||
                (!error.code && error.status >= 500)) {
                const retry = body instanceof ReadableStream ? undefined : (signal) => this.write(path, method, body, new Headers(headers), { intent, revision, signal });
                throw new UnknownWriteError({ ...intent }, method, path, error, revision, response?.headers.get("Location"), retry);
            }
            throw error;
        }
    }
    async mutate(path, body = {}, options = {}) {
        return this.mutateJSON(path, body, options);
    }
    mutateJSON(path, body, options, headers = new Headers()) {
        headers.set("Content-Type", "application/json");
        return this.write(path, options.method ?? "POST", JSON.stringify(body), headers, options);
    }
    async upload(path, data, options = {}) {
        const headers = new Headers({ "Content-Type": "application/octet-stream" });
        if (options.sha256)
            headers.set("X-Content-SHA256", options.sha256);
        return this.write(path, options.method ?? "PUT", data, headers, options);
    }
    waitOperation(id, options = {}) {
        return observeUntil("operation", id, (signal, previous) => this.get(withQuery(operation(id) + "/wait", options.onUpdate
            ? { until: "change", after_revision: previous ? String(previous.revision) : "0" } : { until: "terminal" }), signal), op => !options.onUpdate || terminalStates.has(op.state), options, true);
    }
    async waitOperationSuccess(id, options) {
        const op = await this.waitOperation(id, options);
        if (op.state !== "succeeded" || op.effect === "partial" || op.effect === "unknown") {
            throw new OperationError(op);
        }
        return op;
    }
    wait(id, timeoutMs) { return this.waitOperation(id, { timeoutMs }); }
    page(path, { cursor = "", limit = 100, signal } = {}) {
        return this.get(withQuery(path, { limit: String(checkedInteger(limit, "limit", 1, 500)), cursor }), signal);
    }
    async *pages(path, limit = 100, signal) {
        const seen = new Set();
        let cursor = "";
        do {
            const page = await this.page(path, { limit, cursor, signal });
            yield* page.items;
            cursor = page.next_cursor ?? "";
            if (seen.has(cursor))
                throw new Error("Server did not advance cursor");
            seen.add(cursor);
        } while (cursor);
    }
    async *taskOutput(id, stream = "stdout", offset = 0, signal) {
        for await (const { start, next, gap, bytes } of this.tasks.output(id, { stream, offset, signal })) {
            if (bytes.length || gap || next !== offset)
                yield { start, next, gap, bytes };
            offset = next;
        }
    }
    /** onOpen runs when the response stream opens, even if there are no events to deliver. */
    async *events(lastEventId = "", signal, onOpen) {
        const headers = new Headers({ Accept: "text/event-stream" });
        if (lastEventId)
            headers.set("Last-Event-ID", lastEventId);
        const response = await this.response("events", { headers, signal });
        if (!response.body)
            throw new Error("Event stream has no body");
        const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
        let pending = "";
        let id = lastEventId;
        let type = "message";
        let data = [];
        let dataSize = 0;
        try {
            onOpen?.();
            for (;;) {
                const { value, done } = await reader.read();
                if (done)
                    return;
                pending += value;
                let newline = pending.indexOf("\n");
                while (newline >= 0) {
                    if (newline > (1 << 20))
                        throw new Error("Platform event line exceeds 1 MiB");
                    const line = pending.slice(0, newline).replace(/\r$/, "");
                    pending = pending.slice(newline + 1);
                    if (!line) {
                        if (data.length) {
                            const text = data.join("\n");
                            yield { id, type, data: JSON.parse(text) };
                        }
                        type = "message";
                        data = [];
                        dataSize = 0;
                    }
                    else {
                        const colon = line.indexOf(":");
                        const field = colon < 0 ? line : line.slice(0, colon);
                        const value = colon < 0 ? "" : line.slice(colon + 1).replace(/^ /, "");
                        if (field === "id" && !value.includes("\0"))
                            id = value;
                        if (field === "event")
                            type = value;
                        if (field === "data") {
                            dataSize += value.length + 1;
                            if (dataSize > (1 << 20))
                                throw new Error("Platform event exceeds 1 MiB");
                            data.push(value);
                        }
                    }
                    newline = pending.indexOf("\n");
                }
                if (pending.length > (1 << 20))
                    throw new Error("Platform event line exceeds 1 MiB");
            }
        }
        finally {
            await reader.cancel().catch(() => { });
            reader.releaseLock();
        }
    }
    followEvents(options) { return followEvents(this, options); }
    async browserSocket(path, ticketPath, protocol, signal) {
        const ticket = await this.json(ticketPath, { method: "POST", signal });
        const lifetime = combineSignals(signal, this.transport.signal);
        lifetime.throwIfAborted();
        const url = this.url(path);
        url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
        const socket = new WebSocket(url, [protocol, "ticket." + ticket.ticket]);
        const close = () => socket.close();
        lifetime.addEventListener("abort", close, { once: true });
        socket.addEventListener("close", () => lifetime.removeEventListener("abort", close), { once: true });
        return socket;
    }
    socket(path, protocol, connect) {
        if (!this.token)
            throw new Error("Bearer authentication is required for a header-based socket");
        const url = this.url(path);
        url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
        const headers = new Headers({ Authorization: `Bearer ${this.token}` });
        if (this.clientOptions.organization)
            headers.set("X-Sandbox-Organization", this.clientOptions.organization);
        return connect(url, protocol, headers);
    }
    createMachine(spec, options) { return this.mutate("machines", spec, options); }
    getMachine(id, signal) { return this.get(machine(id), signal); }
    getMachineMetrics(id, signal) { return this.get(machine(id) + "/metrics", signal); }
    getSystemMetrics(signal) { return this.get("system/metrics", signal); }
    listFiles(id, path, signal) {
        const endpoint = machine(id) + "/files/list";
        return this.pages(path === undefined ? endpoint : withQuery(endpoint, { path }), 100, signal);
    }
    downloadFile(id, path, signal) {
        return this.response(withQuery(machine(id) + "/files", { path }), { signal });
    }
    uploadFile(id, path, data, options = {}) {
        return this.upload(withQuery(machine(id) + "/files", { path }), data, options);
    }
    getMachineResources(id, signal) { return this.get(machine(id) + "/resources", signal); }
    async configureResources(id, resources, options = {}) {
        let { revision, generation } = options;
        if (revision === undefined || generation === undefined) {
            const current = await this.getMachine(id, options.signal);
            revision ??= current.revision;
            generation ??= current.binding_generation;
        }
        return this.mutate(machine(id), { resources, expected_generation: generation }, { ...options, method: "PATCH", revision });
    }
    listPrivateNetworks(signal) { return this.pages("networks", 100, signal); }
    getMachineNetwork(id, signal) { return this.get(machine(id) + "/network", signal); }
    async setNetworkDefaults(defaults, options = {}) {
        const revision = options.revision ?? (await this.get("system/settings", options.signal)).revision;
        return this.mutate("system/settings", defaults, { ...options, method: "PATCH", revision });
    }
    getLifecycleStatus(id, signal) {
        return this.get(machine(id) + "/lifecycle", signal);
    }
    async setDefaultLifecyclePolicy(policy, options = {}) {
        const revision = options.revision ?? (await this.get("system/settings", options.signal)).revision;
        return this.mutate("system/settings", { default_lifecycle_policy: policy }, { ...options, method: "PATCH", revision });
    }
    async updateLifecyclePolicy(id, policy, options = {}) {
        const current = options.revision === undefined || options.generation === undefined || options.policyRevision === undefined
            ? await this.getMachine(id, options.signal) : undefined;
        const policyRevision = options.policyRevision ?? current?.lifecycle_policy?.desired_revision;
        if (policyRevision === undefined)
            throw new Error("Machine has no lifecycle policy revision");
        return this.mutate(machine(id), { lifecycle_policy: policy, expected_policy_revision: policyRevision,
            expected_generation: options.generation ?? current?.binding_generation }, { ...options, method: "PATCH", revision: options.revision ?? current?.revision });
    }
    applyDefaultLifecyclePolicy(revision, machines, options) {
        return this.mutate("lifecycle-policy-applications", { default_policy_revision: revision, machines }, options);
    }
    listRunningLeases(id, signal) {
        return this.pages(machine(id) + "/leases", 100, signal);
    }
    async acquireRunningLease(id, reason, ttlSeconds, options = {}) {
        const revision = options.revision ?? (await this.getMachine(id, options.signal)).revision;
        return this.mutate(machine(id) + "/leases", { semantics_version: 2, reason, ttl_seconds: ttlSeconds }, { ...options, revision });
    }
    async renewRunningLease(lease, ttlSeconds, options = {}) {
        if (!lease.lease_token)
            throw new Error("A current running lease token is required");
        const next = await this.mutate("leases/" + segment(lease.lease_id), { lease_token: lease.lease_token, ttl_seconds: ttlSeconds }, { ...options, revision: lease.revision, method: "PATCH" });
        return { ...next, lease_token: lease.lease_token };
    }
    releaseRunningLease(lease, options = {}) {
        if (!lease.lease_token)
            throw new Error("A current running lease token is required");
        return this.mutate("leases/" + segment(lease.lease_id), { lease_token: lease.lease_token }, { ...options, revision: lease.revision, method: "DELETE" });
    }
    async withActivity(id, reason, run, ttlSeconds = 120) {
        let lease = await this.acquireRunningLease(id, reason, ttlSeconds);
        const progress = new AbortController();
        let timer;
        let renewing = Promise.resolve();
        let closed = false;
        const schedule = () => {
            timer = setTimeout(() => {
                renewing = this.renewRunningLease(lease, ttlSeconds).then(next => {
                    lease = next;
                    if (!closed)
                        schedule();
                }).catch(error => progress.abort(error));
            }, ttlSeconds * 1000 / 3);
        };
        schedule();
        let finished = false;
        try {
            const result = await run(progress.signal);
            progress.signal.throwIfAborted();
            finished = true;
            return result;
        }
        finally {
            closed = true;
            clearTimeout(timer);
            await renewing;
            try {
                await this.releaseRunningLease(lease);
            }
            catch (error) {
                if (finished)
                    throw error;
            }
            if (finished)
                progress.signal.throwIfAborted();
        }
    }
    getPrivatePacketWakeRule(id, source, transport, port, signal) {
        return this.get(packetWakeRule(id, source, transport, port), signal);
    }
    async setPrivatePacketWakeRule(id, source, transport, port, enabled, ruleRevision, options = {}) {
        const current = options.revision === undefined || options.generation === undefined ? await this.getMachine(id, options.signal) : undefined;
        return this.mutate(packetWakeRule(id, source, transport, port), {
            enabled, expected_revision: ruleRevision, expected_generation: options.generation ?? current?.binding_generation,
        }, { ...options, revision: options.revision ?? current?.revision, method: "PUT" });
    }
    getOperation(id, signal) { return this.get(operation(id), signal); }
    listBackupPolicies(signal) { return this.pages("backups/policies", 100, signal); }
    listBackups(signal) { return this.pages("backups", 100, signal); }
    getBackup(id, signal) { return this.get("backups/" + segment(id), signal); }
    runBackup(policy, options) {
        return this.mutate("backups/policies/" + segment(policy) + "/runs", {}, options);
    }
    async retryForkTargets(id, options = {}) {
        const revision = options.revision ?? (await this.getOperation(id, options.signal)).revision;
        return this.mutate(operation(id) + "/retry", {}, { ...options, revision });
    }
    cancelOperation(id, options = {}) {
        return this.mutate(operation(id) + "/cancel", {}, options);
    }
    listServices(id, signal) {
        return this.pages(machine(id) + "/services", 100, signal);
    }
    getService(id, signal) { return this.get(service(id), signal); }
    listDesktopSessions(id, signal) {
        return this.pages(machine(id) + "/desktop-sessions", 100, signal);
    }
    async createDesktopSession(id, serviceId, ttlSeconds, options = {}) {
        const current = options.generation === undefined || options.revision === undefined ? await this.getMachine(id, options.signal) : undefined;
        return this.mutate(machine(id) + "/desktop-sessions", {
            service_id: serviceId, expected_generation: options.generation ?? current?.binding_generation, ttl_seconds: ttlSeconds,
        }, { ...options, revision: options.revision ?? current?.revision });
    }
    closeDesktopSession(id, options) {
        return this.mutate("desktop-sessions/" + segment(id), {}, { ...options, method: "DELETE" });
    }
    desktopSocket(id, signal) {
        const path = "desktop-sessions/" + segment(id);
        return this.browserSocket(path + "/tunnel", path + "/tunnel-tickets", "sandbox.rfb.v1", signal);
    }
    listSnapshots(id, signal) {
        return this.pages(id ? machine(id) + "/snapshots" : "snapshots", 100, signal);
    }
    getSnapshot(id, signal) { return this.get(snapshot(id), signal); }
    listMachines(signal) { return this.pages("machines", 100, signal); }
    listVolumes(signal) { return this.pages("volumes", 100, signal); }
    createVolume(spec, options) { return this.mutate("volumes", spec, options); }
    getVolume(id, signal) { return this.get(volume(id), signal); }
    async growVolume(id, capacityBytes, options = {}) {
        const revision = options.revision ?? (await this.getVolume(id, options.signal)).revision;
        return this.mutate(volume(id), { capacity_bytes: capacityBytes }, { ...options, method: "PATCH", revision });
    }
    async deleteVolume(id, options = {}) {
        const revision = options.revision ?? (await this.getVolume(id, options.signal)).revision;
        return this.mutate(volume(id), {}, { ...options, method: "DELETE", revision });
    }
    listVolumeSnapshots(id, signal) {
        return this.pages(volume(id) + "/snapshots", 100, signal);
    }
    getVolumeSnapshot(id, signal) {
        return this.get(volumeSnapshot(id), signal);
    }
    async createVolumeSnapshot(id, options = {}) {
        const revision = options.revision ?? (await this.getVolume(id, options.signal)).revision;
        return this.mutate(volume(id) + "/snapshots", {}, { ...options, revision });
    }
    async deleteVolumeSnapshot(id, options = {}) {
        const revision = options.revision ?? (await this.getVolumeSnapshot(id, options.signal)).volume_revision;
        return this.mutate(volumeSnapshot(id), {}, { ...options, method: "DELETE", revision });
    }
    cloneVolumeSnapshot(id, name, options) {
        return this.mutate(volumeSnapshot(id) + "/clones", { name }, options);
    }
    listVolumeAttachments(id, signal) {
        return this.pages(machine(id) + "/volume-attachments", 100, signal);
    }
    async attachVolume(id, spec, options = {}) {
        const expectedVolumeRevision = spec.expected_volume_revision ?? (await this.getVolume(spec.volume_id, options.signal)).revision;
        return this.machineMutation(id, "volume-attachments", { ...spec, expected_volume_revision: expectedVolumeRevision }, options);
    }
    detachVolume(id, volumeRevision, options) {
        return this.mutate("volume-attachments/" + segment(id), { expected_volume_revision: volumeRevision, expected_generation: options.generation }, { ...options, method: "DELETE" });
    }
    listWorkers(signal) { return this.pages("workers", 100, signal); }
    getWorker(id, signal) { return this.get("workers/" + encodeURIComponent(id), signal); }
    getPlacement(operationId, signal) { return this.get(operation(operationId) + "/placement", signal); }
    setWorkerMode(id, mode, reason, revision, options) {
        return this.mutate("workers/" + encodeURIComponent(id) + "/maintenance", { mode, reason }, { ...options, method: "PATCH", revision });
    }
    revokeWorkerEnrollment(id, generation, reason, revision, options) {
        return this.mutate("workers/" + encodeURIComponent(id) + "/enrollment/revoke", { enrollment_generation: generation, reason }, { ...options, revision });
    }
    listRuntimeProfiles(signal) { return this.pages("runtime-profiles", 100, signal); }
    machineAction(id, action, generation, options) {
        return this.mutate(machine(id) + "/" + action, { expected_generation: generation }, options);
    }
    async machineMutation(id, suffix, body, options = {}) {
        const current = options.revision === undefined || options.generation === undefined
            ? await this.getMachine(id, options.signal) : undefined;
        return this.mutate(machine(id) + (suffix ? "/" + suffix : ""), { ...body, expected_generation: options.generation ?? current?.binding_generation }, { ...options, revision: options.revision ?? current?.revision });
    }
    changePower(id, action, options) {
        return this.machineMutation(id, action, {}, options);
    }
    renameMachine(id, name, options) {
        return this.machineMutation(id, "", { name }, { ...options, method: "PATCH" });
    }
    deleteMachine(id, options = {}) {
        return this.machineMutation(id, "", {}, { ...options, method: "DELETE" });
    }
    startExec(id, spec, options) {
        return this.mutate(machine(id) + "/execs", spec, options);
    }
    async terminateExec(id, signal) {
        return this.json("execs/" + segment(id), { method: "DELETE", signal });
    }
    standby(id, activityPolicy, options) {
        return this.machineMutation(id, "standby", { activity_policy: activityPolicy }, options);
    }
    hibernate(id, activityPolicy, options) {
        return this.machineMutation(id, "hibernate", { activity_policy: activityPolicy }, options);
    }
    startTask(id, spec, options) {
        return this.machineMutation(id, "tasks", spec, options);
    }
    getTask(id, signal) { return this.get(task(id), signal); }
    async cancelTask(id, graceSeconds = 5, options = {}) {
        let revision = options.revision;
        if (revision === undefined) {
            const current = await this.getTask(id, options.signal);
            revision = (await this.getMachine(current.machine_id, options.signal)).revision;
        }
        return this.mutate(task(id) + "/cancel", { grace_seconds: graceSeconds }, { ...options, revision });
    }
    capture(id, purpose, label, { captureMode, managedAutomations, ...options } = {}) {
        return this.machineMutation(id, "snapshots", { purpose, label, capture_mode: captureMode, managed_automations: managedAutomations }, options);
    }
    checkpoint(id, label = "", { managedAutomations, ...options } = {}) {
        return this.machineMutation(id, "snapshots", { label, capture_mode: "vm", managed_automations: managedAutomations }, options);
    }
    clone(id, childName, options) {
        return this.machineMutation(id, "clones", { child_name: childName, copy_policy: "managed_clean" }, options);
    }
    async fork(id, childName, { requireIndependent, memoryForkBackend, isolated, deleteAfter, visibility, ...options } = {}) {
        if (memoryForkBackend && !requireIndependent)
            throw new TypeError("memoryForkBackend requires requireIndependent: true");
        return this.machineMutation(id, "forks", { child_name: childName, require_independent: requireIndependent || undefined, memory_fork_backend: memoryForkBackend, isolated, delete_after: deleteAfter, visibility }, options);
    }
    forkBatch(id, request, options) {
        return this.machineMutation(id, "fork-batches", { require_independent: true, ...request }, options);
    }
    restore(snapshotID, name, { volumeRestorePolicy, managedAutomations, isolated, spec, ...options } = {}) {
        return this.mutate("restores", { snapshot_id: snapshotID, name, volume_restore_policy: volumeRestorePolicy,
            managed_automations: managedAutomations, isolated, spec: spec instanceof MachineSpecBuilder ? spec.build() : spec }, options);
    }
    rollbackVM(id, snapshotID, volumeRestorePolicy = "clone_conflicts", options) {
        return this.machineMutation(id, "rollback", { snapshot_id: snapshotID, volume_restore_policy: volumeRestorePolicy }, options);
    }
    listTokens(signal) { return this.pages("tokens", 100, signal); }
    issueToken(spec, options) { return this.mutate("tokens", spec, options); }
    revokeToken(id, revision, options = {}) {
        return this.mutate("tokens/" + segment(id), {}, { ...options, method: "DELETE", revision });
    }
    async expose(id, spec, options = {}) {
        const revision = options.revision ?? (await this.getMachine(id, options.signal)).revision;
        return this.mutate(machine(id) + "/services", spec, { ...options, revision });
    }
}
/** A browser client using same-origin cookies or the provided bearer credential. */
export class BrowserClient extends Client {
}
