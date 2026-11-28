import { UnknownWriteError } from "./errors.js";
export function guestSelfDeleteHeaders(receipt) {
    return { "If-Control-Epoch": receipt.control_epoch, "Idempotency-Key": receipt.idempotency_key };
}
export class GuestSelfDeleteUnknownError extends UnknownWriteError {
    receipt;
    constructor(receipt, cause, location) {
        const intent = { epoch: receipt.control_epoch, key: receipt.idempotency_key };
        super(intent, "POST", "guest/self-delete", cause, undefined, location);
        this.receipt = receipt;
        this.name = "GuestSelfDeleteUnknownError";
    }
}
