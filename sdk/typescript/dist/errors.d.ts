import type { ErrorDetail, Mutation, Operation } from "./index.js";
export declare class PlatformError extends Error {
    readonly status: number;
    readonly detail: ErrorDetail;
    constructor(status: number, detail: ErrorDetail);
    get code(): string | undefined;
    get operationId(): string | undefined;
    get snapshotId(): string | undefined;
    get runId(): string | undefined;
    get requestId(): string | undefined;
    get execId(): string | undefined;
    get retry(): string | undefined;
    get effect(): import("./index.js").Effect | undefined;
}
export declare class FilesystemError extends PlatformError {
    readonly fileCode: string;
    readonly path?: (string | Uint8Array) | undefined;
    constructor(status: number, detail: ErrorDetail, fileCode: string, path?: (string | Uint8Array) | undefined);
    get platformCode(): string | undefined;
    get code(): string;
}
export declare class MachineFileNotFoundError extends FilesystemError {
}
export declare class MachinePermissionError extends FilesystemError {
}
export declare class MachineFileExistsError extends FilesystemError {
}
export declare class MachineIsADirectoryError extends FilesystemError {
}
export declare class MachineNotADirectoryError extends FilesystemError {
}
export declare function responseError(status: number, detail: ErrorDetail, url: URL, init: RequestInit): PlatformError;
export declare class UnknownWriteError extends PlatformError {
    readonly intent: Mutation;
    readonly method: string;
    readonly path: string;
    readonly revision?: number | undefined;
    readonly retryOriginal?: ((signal?: AbortSignal) => Promise<unknown>) | undefined;
    constructor(intent: Mutation, method: string, path: string, cause: unknown, revision?: number | undefined, location?: string | null, retryOriginal?: ((signal?: AbortSignal) => Promise<unknown>) | undefined);
}
export declare class OperationError extends PlatformError {
    readonly operation: Operation;
    constructor(operation: Operation);
}
export declare class WaitTimeoutError extends Error {
    readonly resource: string;
    readonly id: string;
    constructor(resource: string, id: string);
}
