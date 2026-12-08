import { PlatformError, UnknownWriteError } from "./errors.js";
import { checkedInteger, observeUntil, query } from "./streaming.js";
import { pause } from "./transport.js";
const loginProvider = (provider) => provider === "claude" ? "claude-code" : provider;
const loginPath = (provider) => "agent-accounts/" + encodeURIComponent(loginProvider(provider));
const loginAccountPath = (provider, accountId) => loginPath(provider) + "/" + encodeURIComponent(accountId);
class AgentEventStreamError extends PlatformError {
}
const agentEventStream = "application/x-ndjson";
const path = (id) => "agents/" + encodeURIComponent(id);
const machinePath = (id) => "machines/" + encodeURIComponent(id) + "/agents";
const unknown = (error) => error instanceof UnknownWriteError ||
    error instanceof PlatformError && (error.effect === "unknown" || error.code === "OUTCOME_UNKNOWN");
const retryableRead = (error) => error instanceof TypeError ||
    error instanceof PlatformError && (error.status >= 500 || ["SERVICE_NOT_READY", "OPERATION_IN_PROGRESS"].includes(error.code ?? ""));
const closed = new Set(["closed", "failed", "not_adopted"]);
function targetTurn(message) {
    if (message.error_code || ["discarded", "cancelled", "rejected"].includes(message.queue_state ?? "")) {
        throw new Error(message.error_code ?? `Agent message was ${message.queue_state}`);
    }
    return message.target_turn_id;
}
async function verify(read, original, signal) {
    try {
        return await read();
    }
    catch {
        signal?.throwIfAborted();
        throw original;
    }
}
export class AgentSessionsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    startLogin(provider, options = {}) {
        const { method = provider === "codex" ? "device_code" : "oauth_pkce", label, accountId, ...write } = options;
        const body = { method };
        if (label !== undefined)
            body.label = label;
        if (accountId !== undefined)
            body.account_id = accountId;
        return this.client.mutate(loginPath(provider) + "/start", body, write);
    }
    listLogins(signal) {
        return this.client.get("agent-accounts", signal);
    }
    async getLogin(provider, signal) {
        const { items } = await this.client.get("agent-accounts", signal);
        const status = items.find(item => item.provider === loginProvider(provider));
        if (!status)
            throw new RangeError("Unknown Agent subscription provider: " + provider);
        return status;
    }
    completeLogin(provider, flowId, code, options) {
        const { label, accountId, autoSync, setDefault, ...write } = options ?? {};
        const body = { flow_id: flowId, code };
        if (label !== undefined)
            body.label = label;
        if (accountId !== undefined)
            body.account_id = accountId;
        if (autoSync !== undefined)
            body.auto_sync = autoSync;
        if (setDefault !== undefined)
            body.set_default = setDefault;
        return this.client.mutate(loginPath(provider) + "/complete", body, write);
    }
    importLogin(provider, input, options) {
        const body = input.setupToken !== undefined
            ? { method: "setup_token", setup_token: input.setupToken, ...(input.accountEmail ? { account_email: input.accountEmail } : {}) }
            : { method: "import", credentials_json: input.credentialsJson };
        if (input.label !== undefined)
            body.label = input.label;
        if (input.accountId !== undefined)
            body.account_id = input.accountId;
        if (input.autoSync !== undefined)
            body.auto_sync = input.autoSync;
        if (input.setDefault !== undefined)
            body.set_default = input.setDefault;
        return this.client.mutate(loginPath(provider) + "/complete", body, options);
    }
    waitForLogin(provider, flowId, options = {}) {
        if (provider !== "codex")
            throw new TypeError("Device authorization wait is only available for Codex");
        const { label, accountId, autoSync, setDefault, ...rest } = options;
        const body = { flow_id: flowId };
        if (label !== undefined)
            body.label = label;
        if (accountId !== undefined)
            body.account_id = accountId;
        if (autoSync !== undefined)
            body.auto_sync = autoSync;
        if (setDefault !== undefined)
            body.set_default = setDefault;
        return observeUntil("agent login", flowId, async (signal, previous) => {
            if (previous && "status" in previous)
                await pause(1000 * Math.max(1, previous.interval ?? 1), signal);
            return this.client.mutate("agent-accounts/codex/poll", body, { ...rest, signal });
        }, state => !("status" in state), { timeoutMs: options.timeoutMs ?? 900000, signal: options.signal }, true);
    }
    updateLogin(provider, patch, options) {
        const body = {};
        if (patch.autoSync !== undefined)
            body.auto_sync = patch.autoSync;
        if (patch.defaultAccountId !== undefined)
            body.default_account_id = patch.defaultAccountId;
        return this.client.mutate(loginPath(provider), body, { ...options, method: "PATCH" });
    }
    updateLoginAccount(provider, accountId, patch, options) {
        const body = {};
        if (patch.label !== undefined)
            body.label = patch.label;
        if (patch.isDefault !== undefined)
            body.is_default = patch.isDefault;
        return this.client.mutate(loginAccountPath(provider, accountId), body, { ...options, method: "PATCH" });
    }
    deployLoginAccount(provider, accountId, target = {}, options) {
        const body = {};
        if (target.machineId !== undefined)
            body.machine_id = target.machineId;
        if (target.machineIds !== undefined)
            body.machine_ids = target.machineIds;
        if (target.allMachines)
            body.all_machines = true;
        if (target.assign !== undefined)
            body.assign = target.assign;
        return this.client.mutate(loginAccountPath(provider, accountId) + "/sync", body, options);
    }
    logout(provider, options) {
        const { accountId, ...write } = options ?? {};
        const endpoint = accountId ? loginAccountPath(provider, accountId) : loginPath(provider);
        return this.client.mutate(endpoint, {}, { ...write, method: "DELETE" });
    }
    getMachineAuth(machineId, signal) {
        return this.client.get("machines/" + encodeURIComponent(machineId) + "/agent-auth", signal);
    }
    assignMachineAuth(machineId, provider, assignment, options) {
        const mode = assignment.mode ?? (assignment.accountId ? "account" : "default");
        const body = { mode, sync: assignment.sync ?? true };
        if (assignment.accountId !== undefined)
            body.account_id = assignment.accountId;
        return this.client.mutate("machines/" + encodeURIComponent(machineId) + "/agent-auth/" + encodeURIComponent(loginProvider(provider)), body, { ...options, method: "PUT" });
    }
    syncMachineAuth(machineId, target = {}, options) {
        const body = {};
        if (target.provider !== undefined)
            body.provider = loginProvider(target.provider);
        if (target.accountId !== undefined)
            body.account_id = target.accountId;
        return this.client.mutate("machines/" + encodeURIComponent(machineId) + "/agent-auth/sync", body, options);
    }
    list(machineId, signal) {
        return this.client.pages(machinePath(machineId), 100, signal);
    }
    harnesses(machineId, signal) {
        return this.client.get("machines/" + encodeURIComponent(machineId) + "/agent-harnesses", signal);
    }
    get(sessionId, signal) {
        return this.client.get(path(sessionId), signal);
    }
    byRequest(machineId, requestId, signal) {
        return this.client.get(machinePath(machineId) + "/by-request/" + encodeURIComponent(requestId), signal);
    }
    /** Submit the durable start operation and return its receipt immediately. */
    async startOperation(machineId, spec, options = {}) {
        const current = options.revision === undefined || options.generation === undefined
            ? await this.client.getMachine(machineId, options.signal) : undefined;
        return this.client.mutate(machinePath(machineId), {
            ...spec, request_id: spec.request_id ?? options.intent?.key ?? crypto.randomUUID(),
            expected_generation: options.generation ?? current?.binding_generation,
        }, { ...options, revision: options.revision ?? current?.revision });
    }
    /** Start a session and wait until it can receive its first message. */
    async start(machineId, spec, { timeoutMs, ...options } = {}) {
        const requestId = spec.request_id ?? options.intent?.key ?? crypto.randomUUID();
        const { signal } = options;
        let operationId;
        try {
            operationId = (await this.startOperation(machineId, { ...spec, request_id: requestId }, options)).operation_id;
        }
        catch (error) {
            if (!unknown(error))
                throw error;
            operationId = error.operationId ??
                (await verify(() => this.byRequest(machineId, requestId, signal), error, signal)).operation_id;
            if (!operationId)
                throw error;
        }
        if (!operationId)
            throw new Error("Agent start returned no operation receipt");
        const receipt = operationId;
        let committed = false;
        return observeUntil("agent session", requestId, async (observe) => {
            if (!committed) {
                await this.client.waitOperationSuccess(receipt, { timeoutMs: 0, signal: observe });
                committed = true;
            }
            const session = await this.byRequest(machineId, requestId, observe);
            if (!session.session_id || session.operation_id !== receipt)
                throw new Error("Agent start returned a different session receipt");
            if (closed.has(session.state))
                throw new Error(session.error_code ?? `Agent session is ${session.state}`);
            return session;
        }, session => session.state === "idle" || session.state === "running", { timeoutMs, signal });
    }
    branch(machineId, forkOperationId, sourceSessionId, spec, options) {
        return this.startOperation(machineId, { ...spec, fork_operation_id: forkOperationId, source_session_id: sourceSessionId }, options);
    }
    request(sessionId, requestId, signal) {
        return this.client.get(path(sessionId) + "/requests/" + encodeURIComponent(requestId), signal);
    }
    async send(sessionId, input, options = {}) {
        const requestId = input.request_id ?? options.intent?.key ?? crypto.randomUUID();
        try {
            return await this.client.mutate(path(sessionId) + "/messages", { ...input, request_id: requestId }, options);
        }
        catch (error) {
            if (!unknown(error))
                throw error;
            return verify(() => this.request(sessionId, requestId, options.signal), error, options.signal);
        }
    }
    turn(sessionId, turnId, signal) {
        return this.client.get(path(sessionId) + "/turns/" + encodeURIComponent(turnId), signal);
    }
    eventPage(sessionId, afterSeq = 0, signal) {
        return this.client.get(query(path(sessionId) + "/events", { after_seq: String(checkedInteger(afterSeq, "afterSeq")), limit: "100" }), signal);
    }
    watch(sessionId, options = {}) {
        return this.events(sessionId, { ...options, follow: true });
    }
    async *eventPages(sessionId, afterSeq, follow, signal) {
        if (!follow) {
            yield await this.eventPage(sessionId, afterSeq, signal);
            return;
        }
        const route = query(path(sessionId) + "/events", { after_seq: String(checkedInteger(afterSeq, "afterSeq")) });
        const response = await this.client.response(route, { headers: { Accept: agentEventStream }, signal });
        if (response.headers.get("Content-Type") !== agentEventStream) {
            yield await response.json();
            return;
        }
        if (!response.body)
            throw new Error("Agent event stream has no body");
        const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
        let pending = "";
        try {
            for (;;) {
                const { value, done } = await reader.read();
                if (done)
                    throw new TypeError("Agent event stream closed before completion");
                pending += value;
                let newline = pending.indexOf("\n");
                while (newline >= 0) {
                    const line = pending.slice(0, newline);
                    pending = pending.slice(newline + 1);
                    if (line.trim())
                        yield JSON.parse(line);
                    newline = pending.indexOf("\n");
                }
            }
        }
        finally {
            await reader.cancel().catch(() => { });
            reader.releaseLock();
        }
    }
    async *events(sessionId, { afterSeq = 0, follow = true, signal, onGap } = {}) {
        let failures = 0;
        for (;;) {
            signal?.throwIfAborted();
            const initial = afterSeq;
            try {
                for await (const page of this.eventPages(sessionId, afterSeq, follow, signal)) {
                    if (page.error)
                        throw new AgentEventStreamError(page.error.status, page.error);
                    if (page.next_after_seq > afterSeq)
                        failures = 0;
                    if (page.gap) {
                        const resume = checkedInteger(page.resume_after_seq ?? page.next_after_seq, "resumeAfterSeq", afterSeq);
                        if (!onGap)
                            throw new AgentEventGap(resume);
                        onGap(resume);
                        afterSeq = resume;
                    }
                    for (const event of page.items) {
                        signal?.throwIfAborted();
                        if (event.seq > afterSeq) {
                            afterSeq = event.seq;
                            yield event;
                        }
                    }
                    afterSeq = checkedInteger(page.next_after_seq, "nextAfterSeq", afterSeq);
                    if (page.complete)
                        return;
                }
            }
            catch (error) {
                signal?.throwIfAborted();
                if (error instanceof AgentEventStreamError || !follow || !retryableRead(error) || failures++ >= 5)
                    throw error;
            }
            if (!follow && afterSeq === initial)
                return;
            if (follow && afterSeq === initial)
                await pause(400, signal);
        }
    }
    interrupt(sessionId, target = {}, options) {
        return this.client.mutate(path(sessionId) + "/interrupt", target, options);
    }
    respond(sessionId, providerRequestId, response, options) {
        return this.client.mutate(path(sessionId) + "/respond", {
            provider_request_id: providerRequestId, response,
        }, options);
    }
    close(sessionId, whenDone = false, options) {
        return this.client.mutate(path(sessionId) + "/close", { when_done: whenDone }, options);
    }
    runs(machineIdOrFilters, signal) {
        const { machineId, sessionId, since } = typeof machineIdOrFilters === "string"
            ? { machineId: machineIdOrFilters } : machineIdOrFilters ?? {};
        const filters = {};
        if (machineId)
            filters.machine_id = machineId;
        if (sessionId)
            filters.session_id = sessionId;
        if (since)
            filters.since = since instanceof Date ? since.toISOString() : since;
        return this.client.pages(Object.keys(filters).length ? query("agent-runs", filters) : "agent-runs", 100, signal);
    }
    history(machineIdOrFilters, signal) {
        return this.runs(machineIdOrFilters, signal);
    }
    wait(sessionId, requestId, options) {
        let failures = 0;
        return observeUntil("agent request", requestId, async (signal) => {
            try {
                const message = await this.request(sessionId, requestId, signal);
                const target = targetTurn(message);
                const turn = target ? await this.turn(sessionId, target, signal) : undefined;
                failures = 0;
                return turn;
            }
            catch (error) {
                signal.throwIfAborted();
                if (!retryableRead(error) || failures++ >= 5)
                    throw error;
                return undefined;
            }
        }, turn => Boolean(turn?.finish_reason), options);
    }
    waitWithEvents(sessionId, sent, afterSeq, onEvent, options) {
        const requestId = sent.request_id;
        return observeUntil("agent request", requestId, async (signal) => {
            let target = targetTurn(sent);
            while (!target) {
                target = targetTurn(await this.request(sessionId, requestId, signal));
                if (!target)
                    await pause(350, signal);
            }
            const before = await this.turn(sessionId, target, signal);
            for await (const event of this.events(sessionId, { afterSeq, follow: !before.finish_reason, signal })) {
                if (event.turn_id === target) {
                    await onEvent(event);
                    if (event.type === "turn.finished")
                        break;
                }
            }
            const turn = before.finish_reason ? before : await this.turn(sessionId, target, signal);
            if (!turn.finish_reason)
                throw new Error("Agent event stream ended before the turn completed");
            return turn;
        }, () => true, options, true);
    }
    async run(machineId, input, options = {}) {
        const { sessionId, start, keep = false, signal, timeoutMs, onEvent } = options;
        if (sessionId && start)
            throw new TypeError("A reused agent session cannot accept start settings");
        if (!sessionId && !start)
            throw new TypeError("Start settings are required for a new agent session");
        let afterSeq = 0;
        if (sessionId) {
            const current = await this.get(sessionId, signal);
            afterSeq = current.last_seq ?? 0;
            if (current.machine_id !== machineId)
                throw new TypeError("The session belongs to a different machine");
            if (closed.has(current.state))
                throw new Error(current.error_code ?? `Agent session is ${current.state}`);
        }
        const close = !sessionId && !keep;
        const startId = start && (start.request_id ?? options.intent?.key ?? crypto.randomUUID());
        let id = sessionId;
        let operationId;
        let sent;
        const requestId = input.request_id ?? crypto.randomUUID();
        let turn;
        try {
            if (start && startId) {
                const session = await this.start(machineId, { ...start, request_id: startId }, options);
                id = session.session_id;
                operationId = session.operation_id;
                afterSeq = session.last_seq ?? 0;
            }
            if (!id)
                throw new Error("Agent start returned no session ID");
            sent = await this.send(id, { ...input, request_id: requestId }, { signal });
            turn = onEvent
                ? await this.waitWithEvents(id, sent, afterSeq, onEvent, { timeoutMs, signal })
                : await this.wait(id, requestId, { timeoutMs, signal });
        }
        catch (error) {
            const cleanup = AbortSignal.timeout(5000);
            if (close && !id && startId) {
                id = (await this.byRequest(machineId, startId, cleanup).catch(() => undefined))?.session_id;
            }
            if (id && close)
                await this.close(id, false, { signal: cleanup }).catch(() => { });
            if (id && !close && signal?.aborted) {
                const owned = await this.request(id, requestId, cleanup).catch(() => sent);
                if (owned?.message_id && owned.delivery !== "joined") {
                    await this.interrupt(id, { message_id: owned.message_id }, { signal: cleanup }).catch(() => { });
                }
            }
            throw error;
        }
        const result = {
            session_id: id, operation_id: operationId, request_id: requestId, turn,
            reason: turn.finish_reason ?? "unknown", reply: turn.last_reply ?? "", kept: !close,
        };
        if (!result.kept) {
            try {
                await this.close(id, true, { signal });
            }
            catch (error) {
                result.kept = true;
                result.close_error = error instanceof Error ? error.message : String(error);
            }
        }
        return result;
    }
}
export class AgentEventGap extends Error {
    resumeAfterSeq;
    constructor(resumeAfterSeq) {
        super(`Agent events resume after sequence ${resumeAfterSeq}`);
        this.resumeAfterSeq = resumeAfterSeq;
        this.name = "AgentEventGap";
    }
}
