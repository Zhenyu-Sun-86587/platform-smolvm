import type { Client, PlatformEvent } from "./index.js"
import { combineSignals, pause, timeoutSignal } from "./transport.js"
import { WaitTimeoutError } from "./errors.js"

export function query(path: string, params: Record<string, string>) {
  return path + (path.includes("?") ? "&" : "?") + new URLSearchParams(params)
}

export interface WaitOptions<T> {
  timeoutMs?: number
  signal?: AbortSignal
  onUpdate?: (value: T) => void
}

export async function observeUntil<T>(
  resource: string, id: string, read: (signal: AbortSignal) => Promise<T>, done: (value: T) => boolean,
  { timeoutMs = 180000, signal, onUpdate }: WaitOptions<T> = {},
): Promise<T> {
  const timeout = timeoutSignal(timeoutMs)
  const observe = combineSignals(signal, timeout)
  try {
    for (;;) {
      const value = await read(observe)
      observe.throwIfAborted()
      onUpdate?.(value)
      if (done(value)) return value
      await pause(350, observe)
    }
  } catch (error) {
    signal?.throwIfAborted()
    if (timeout?.aborted) throw new WaitTimeoutError(resource, id)
    throw error
  }
}

export function checkedInteger(value: number, name: string, min = 0, max = Number.MAX_SAFE_INTEGER) {
  if (!Number.isSafeInteger(value) || value < min || value > max) {
    throw new RangeError(`${name} must be an integer between ${min} and ${max}`)
  }
  return value
}

export function decodeBytes(encoded: string | undefined) {
  return Uint8Array.from(atob(encoded ?? ""), byte => byte.charCodeAt(0))
}

export async function retryRead<T>(read: () => Promise<T>, signal?: AbortSignal): Promise<T> {
  for (let attempt = 0; ; attempt++) {
    try {
      return await read()
    } catch (error) {
      signal?.throwIfAborted()
      if (attempt >= 2 || !(error instanceof TypeError)) throw error
      await pause(200 * (attempt + 1), signal)
    }
  }
}

export interface FollowEventsOptions {
  lastEventId?: string
  reconnectDelayMs?: number
  signal?: AbortSignal
  until?: (event: PlatformEvent) => boolean
}

function alreadyDelivered(last: string, next: string) {
  if (last === next) return true
  const prior = /^(.+):([0-9]+)$/.exec(last)
  const candidate = /^(.+):([0-9]+)$/.exec(next)
  return !!(prior && candidate && prior[1] === candidate[1] && BigInt(candidate[2]) <= BigInt(prior[2]))
}

export async function* followEvents(
  client: Client, { lastEventId = "", reconnectDelayMs = 400, signal, until }: FollowEventsOptions = {},
): AsyncGenerator<PlatformEvent> {
  checkedInteger(reconnectDelayMs, "reconnectDelayMs", 0, 0x7fffffff)
  for (;;) {
    signal?.throwIfAborted()
    try {
      for await (const event of client.events(lastEventId, signal)) {
        if (!event.id) throw new Error("Platform event is missing its replay cursor")
        if (alreadyDelivered(lastEventId, event.id)) continue
        lastEventId = event.id
        yield event
        if (until?.(event)) return
      }
    } catch (error) {
      signal?.throwIfAborted()
      if (!(error instanceof TypeError)) throw error
    }
    await pause(reconnectDelayMs, signal)
  }
}
