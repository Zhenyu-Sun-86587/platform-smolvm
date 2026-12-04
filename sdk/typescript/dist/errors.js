export class PlatformError extends Error {
    status;
    detail;
    constructor(status, detail) {
        super(detail.message ?? `HTTP ${status}`);
        this.status = status;
        this.detail = detail;
        this.name = "PlatformError";
    }
    get code() { return this.detail.code; }
    get operationId() { return this.detail.operation_id; }
    get snapshotId() { return this.detail.snapshot_id; }
    get runId() { return this.detail.run_id; }
    get requestId() { return this.detail.request_id; }
    get execId() { return this.detail.exec_id; }
    get retry() { return this.detail.retry; }
    get effect() { return this.detail.effect; }
}
export class UnknownWriteError extends PlatformError {
    intent;
    method;
    path;
    revision;
    retryOriginal;
    constructor(intent, method, path, cause, revision, location, retryOriginal) {
        const prior = cause instanceof PlatformError ? cause : undefined;
        const receipt = /^\/v1\/(operations|execs|automation-runs)\/([a-zA-Z0-9_-]+)$/.exec(location ?? "");
        super(prior?.status ?? 0, {
            code: "OUTCOME_UNKNOWN", effect: "unknown",
            retry: receipt?.[1] === "operations" ? "poll_operation" : "verify_original_intent",
            operation_id: receipt?.[1] === "operations" ? receipt[2] : undefined,
            exec_id: receipt?.[1] === "execs" ? receipt[2] : undefined,
            run_id: receipt?.[1] === "automation-runs" ? receipt[2] : undefined,
            message: "The platform write outcome is unknown. Recover the original intent before resubmitting.",
            ...prior?.detail,
        });
        this.intent = intent;
        this.method = method;
        this.path = path;
        this.revision = revision;
        this.retryOriginal = retryOriginal;
        this.name = "UnknownWriteError";
        this.cause = cause;
    }
}
export class OperationError extends PlatformError {
    operation;
    constructor(operation) {
        const fallback = operation.effect === "unknown" ? "OUTCOME_UNKNOWN"
            : operation.effect === "partial" ? "OPERATION_PARTIAL"
                : "OPERATION_" + operation.state.toUpperCase();
        super(200, {
            code: fallback,
            message: `Operation ${operation.operation_id} ended in ${operation.state} with effect ${operation.effect}`,
            ...operation.error, effect: operation.effect, operation_id: operation.operation_id
        });
        this.operation = operation;
        this.name = "OperationError";
    }
}
export class WaitTimeoutError extends Error {
    resource;
    id;
    constructor(resource, id) {
        super(`Timed out observing ${resource} ${id}`);
        this.resource = resource;
        this.id = id;
        this.name = "WaitTimeoutError";
    }
}
