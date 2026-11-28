import { PlatformError, UnknownWriteError } from "./errors.js";
import { checkedInteger, observeUntil, query } from "./streaming.js";
import { pause } from "./transport.js";
const path = (id) => "agents/" + encodeURIComponent(id);
const machinePath = (id) => "machines/" + encodeURIComponent(id) + "/agents";
const unknown = (error) => error instanceof UnknownWriteError ||
    error instanceof PlatformError && (error.effect === "unknown" || error.code === "OUTCOME_UNKNOWN");
const retryableRead = (error) => error instanceof TypeError ||
    error instanceof PlatformError && (error.status >= 500 || ["SERVICE_NOT_READY", "OPERATION_IN_PROGRESS"].includes(error.code ?? ""));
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
    async start(machineId, spec, options = {}) {
        const current = options.revision === undefined || options.generation === undefined
            ? await this.client.getMachine(machineId, options.signal) : undefined;
        return this.client.mutate(machinePath(machineId), {
            ...spec, request_id: spec.request_id ?? options.intent?.key ?? crypto.randomUUID(),
            expected_generation: options.generation ?? current?.binding_generation,
        }, { ...options, revision: options.revision ?? current?.revision });
    }
    branch(machineId, forkOperationId, sourceSessionId, spec, options) {
        return this.start(machineId, { ...spec, fork_operation_id: forkOperationId, source_session_id: sourceSessionId }, options);
    }
    request(sessionId, requestId, signal) {
        return this.client.get(path(sessionId) + "/requests/" + encodeURIComponent(requestId), signal);
    }
    send(sessionId, input, options = {}) {
        return this.client.mutate(path(sessionId) + "/messages", {
            ...input, request_id: input.request_id ?? options.intent?.key ?? crypto.randomUUID(),
        }, options);
    }
    turn(sessionId, turnId, signal) {
        return this.client.get(path(sessionId) + "/turns/" + encodeURIComponent(turnId), signal);
    }
    eventPage(sessionId, afterSeq = 0, signal) {
        return this.client.get(query(path(sessionId) + "/events", { after_seq: String(checkedInteger(afterSeq, "afterSeq")), limit: "100" }), signal);
    }
    async *events(sessionId, { afterSeq = 0, follow = true, signal, onGap } = {}) {
        let failures = 0;
        for (;;) {
            signal?.throwIfAborted();
            let page;
            try {
                page = await this.eventPage(sessionId, afterSeq, signal);
                failures = 0;
            }
            catch (error) {
                signal?.throwIfAborted();
                if (!follow || !retryableRead(error) || failures++ >= 5)
                    throw error;
                await pause(400, signal);
                continue;
            }
            const initial = afterSeq;
            if (page.gap) {
                const resume = checkedInteger(page.resume_after_seq ?? page.next_after_seq, "resumeAfterSeq", afterSeq);
                if (!onGap)
                    throw new AgentEventGap(resume);
                onGap(resume);
                afterSeq = resume;
            }
            for (const event of page.items) {
                if (event.seq > afterSeq) {
                    afterSeq = event.seq;
                    yield event;
                }
            }
            const next = checkedInteger(page.next_after_seq, "nextAfterSeq", afterSeq);
            const advanced = next > initial;
            afterSeq = next;
            if (page.complete || !follow && !advanced)
                return;
            if (!advanced)
                await pause(400, signal);
        }
    }
    interrupt(sessionId, target, options) {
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
    runs(machineId, signal) {
        return this.client.pages(machineId ? query("agent-runs", { machine_id: machineId }) : "agent-runs", 100, signal);
    }
    wait(sessionId, requestId, options) {
        let failures = 0;
        return observeUntil("agent request", requestId, async (signal) => {
            try {
                const message = await this.request(sessionId, requestId, signal);
                let turn;
                if (message.error_code || ["discarded", "cancelled", "rejected"].includes(message.queue_state ?? "")) {
                    throw new Error(message.error_code ?? `Agent message was ${message.queue_state}`);
                }
                if (message.target_turn_id)
                    turn = await this.turn(sessionId, message.target_turn_id, signal);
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
    async run(machineId, input, options = {}) {
        const { sessionId, start, keep = false, signal, timeoutMs } = options;
        if (sessionId && start)
            throw new TypeError("A reused agent session cannot accept start settings");
        if (!sessionId && !start)
            throw new TypeError("Start settings are required for a new agent session");
        if (sessionId && (await this.get(sessionId, signal)).machine_id !== machineId) {
            throw new TypeError("The session belongs to a different machine");
        }
        let id = sessionId;
        let operationId;
        let sent;
        const requestId = input.request_id ?? crypto.randomUUID();
        let turn;
        try {
            if (start) {
                const startId = start.request_id ?? options.intent?.key ?? crypto.randomUUID();
                try {
                    operationId = (await this.start(machineId, { ...start, request_id: startId }, options)).operation_id;
                }
                catch (error) {
                    if (!unknown(error))
                        throw error;
                    operationId = error.operationId ??
                        (await verify(() => this.byRequest(machineId, startId, signal), error, signal)).operation_id;
                    if (!operationId)
                        throw error;
                }
                id = (await this.byRequest(machineId, startId, signal)).session_id;
                await this.client.waitOperationSuccess(operationId, { timeoutMs, signal });
            }
            if (!id)
                throw new Error("Agent start returned no session ID");
            try {
                sent = await this.send(id, { ...input, request_id: requestId }, { signal });
            }
            catch (error) {
                if (!unknown(error))
                    throw error;
                const session = id;
                sent = await verify(() => this.request(session, requestId, signal), error, signal);
            }
            turn = await this.wait(id, requestId, { timeoutMs, signal });
        }
        catch (error) {
            if (id && !sessionId)
                await this.close(id, false, { signal: AbortSignal.timeout(5000) }).catch(() => { });
            if (id && sessionId && signal?.aborted) {
                const cleanup = AbortSignal.timeout(5000);
                const owned = await this.request(id, requestId, cleanup).catch(() => sent);
                if (owned?.message_id && owned.delivery !== "joined") {
                    await this.interrupt(id, { message_id: owned.message_id }, { signal: cleanup }).catch(() => { });
                }
            }
            throw error;
        }
        const result = {
            session_id: id, operation_id: operationId, request_id: requestId, turn,
            reply: turn.last_reply ?? "", kept: Boolean(keep || sessionId),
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
