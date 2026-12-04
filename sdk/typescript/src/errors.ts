import type { ErrorDetail, Mutation, Operation } from "./index.js"

export class PlatformError extends Error {
  constructor(readonly status: number, readonly detail: ErrorDetail) {
    super(detail.message ?? `HTTP ${status}`)
    this.name = "PlatformError"
  }

  get code() { return this.detail.code }
  get operationId() { return this.detail.operation_id }
  get snapshotId() { return this.detail.snapshot_id }
  get runId() { return this.detail.run_id }
  get requestId() { return this.detail.request_id }
  get execId() { return this.detail.exec_id }
  get retry() { return this.detail.retry }
  get effect() { return this.detail.effect }
}

export class UnknownWriteError extends PlatformError {
  constructor(readonly intent: Mutation, readonly method: string, readonly path: string, cause: unknown,
    readonly revision?: number, location?: string | null,
    readonly retryOriginal?: (signal?: AbortSignal) => Promise<unknown>) {
    const prior = cause instanceof PlatformError ? cause : undefined
    const receipt = /^\/v1\/(operations|execs|automation-runs)\/([a-zA-Z0-9_-]+)$/.exec(location ?? "")
    super(prior?.status ?? 0, {
      code: "OUTCOME_UNKNOWN", effect: "unknown",
      retry: receipt?.[1] === "operations" ? "poll_operation" : "verify_original_intent",
      operation_id: receipt?.[1] === "operations" ? receipt[2] : undefined,
      exec_id: receipt?.[1] === "execs" ? receipt[2] : undefined,
      run_id: receipt?.[1] === "automation-runs" ? receipt[2] : undefined,
      message: "The platform write outcome is unknown. Recover the original intent before resubmitting.",
      ...prior?.detail,
    })
    this.name = "UnknownWriteError"
    this.cause = cause
  }
}

export class OperationError extends PlatformError {
  constructor(readonly operation: Operation) {
    const fallback = operation.effect === "unknown" ? "OUTCOME_UNKNOWN"
      : operation.effect === "partial" ? "OPERATION_PARTIAL"
      : "OPERATION_" + operation.state.toUpperCase()
    super(200, {
      code: fallback,
      message: `Operation ${operation.operation_id} ended in ${operation.state} with effect ${operation.effect}`,
      ...operation.error, effect: operation.effect, operation_id: operation.operation_id
    })
    this.name = "OperationError"
  }
}

export class WaitTimeoutError extends Error {
  constructor(readonly resource: string, readonly id: string) {
    super(`Timed out observing ${resource} ${id}`)
    this.name = "WaitTimeoutError"
  }
}
