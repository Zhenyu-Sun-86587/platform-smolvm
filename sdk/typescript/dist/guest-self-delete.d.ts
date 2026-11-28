import { UnknownWriteError } from "./errors.js";
/** Retain these coordinates outside the Guest before submitting self-delete. */
export interface GuestSelfDeleteIntent {
    machine_id: string;
    control_epoch: string;
    idempotency_key: string;
}
export declare function guestSelfDeleteHeaders(receipt: GuestSelfDeleteIntent): {
    "If-Control-Epoch": string;
    "Idempotency-Key": string;
};
export declare class GuestSelfDeleteUnknownError extends UnknownWriteError {
    readonly receipt: GuestSelfDeleteIntent;
    constructor(receipt: GuestSelfDeleteIntent, cause: unknown, location?: string | null);
}
