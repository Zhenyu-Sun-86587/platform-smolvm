import type { Mutation } from "./index.js"
import { UnknownWriteError } from "./errors.js"

/** Retain these coordinates outside the Guest before submitting self-delete. */
export interface GuestSelfDeleteIntent {
  machine_id: string
  control_epoch: string
  idempotency_key: string
}

export function guestSelfDeleteHeaders(receipt: GuestSelfDeleteIntent) {
  return { "If-Control-Epoch": receipt.control_epoch, "Idempotency-Key": receipt.idempotency_key }
}

export class GuestSelfDeleteUnknownError extends UnknownWriteError {
  constructor(readonly receipt: GuestSelfDeleteIntent, cause: unknown, location?: string | null) {
    const intent: Mutation = { epoch: receipt.control_epoch, key: receipt.idempotency_key }
    super(intent, "POST", "guest/self-delete", cause, undefined, location)
    this.name = "GuestSelfDeleteUnknownError"
  }
}
