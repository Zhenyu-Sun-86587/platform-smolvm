import { spawn } from "node:child_process"
import { createInterface } from "node:readline"
import { GuestLocalBridgeResource } from "./guest-local-bridge.js"
import type { Client } from "./index.js"

export interface LocalCDPBrowser {
  on(event: "disconnected", listener: () => void): unknown
}

export interface LocalBrowserConnector<B extends LocalCDPBrowser> {
  connectOverCDP(endpoint: string, options?: { timeout?: number }): Promise<B>
}

export interface LocalBrowserOptions {
  device: string
  signal?: AbortSignal
  timeoutMs?: number
  sandboxctl?: string
}

export class NodeGuestLocalBridgeResource extends GuestLocalBridgeResource {
  constructor(client: Client, private readonly relayPort: number) { super(client) }

  async connectBrowser<B extends LocalCDPBrowser>(chromium: LocalBrowserConnector<B>,
    { device, signal, timeoutMs = 35000, sandboxctl = "sandboxctl" }: LocalBrowserOptions): Promise<B> {
    if (!device || device.startsWith("-") || /[\r\n\0]/.test(device)) throw new TypeError("Select an authorized device by name or ID")
    if (!Number.isInteger(timeoutMs) || timeoutMs < 1 || timeoutMs > 120000) throw new RangeError("Invalid browser connection timeout")
    signal?.throwIfAborted()
    const process = spawn(sandboxctl, ["guest", "--relay-port", String(this.relayPort), "local", "browser", "--", device],
      { stdio: ["ignore", "pipe", "pipe"] })
    let detail = ""
    process.stderr.setEncoding("utf8").on("data", part => { detail = (detail + part).slice(-4096) })
    const lines = createInterface({ input: process.stdout })
    const abort = () => process.kill()
    signal?.addEventListener("abort", abort, { once: true })
    if (signal?.aborted) abort()
    process.once("close", () => signal?.removeEventListener("abort", abort))
    try {
      const target = await new Promise<string>((resolve, reject) => {
        const timeout = setTimeout(() => reject(new Error("Timed out connecting to the local device browser")), timeoutMs)
        const done = () => clearTimeout(timeout)
        process.once("error", error => { done(); reject(error) })
        process.once("close", () => {
          done()
          reject(new Error(detail.trim() || "The authorized device browser could not start"))
        })
        lines.once("line", line => { done(); resolve(line) })
      })
      signal?.throwIfAborted()
      const endpoint = new URL((JSON.parse(target) as { cdp_url: string }).cdp_url)
      if (endpoint.protocol !== "ws:" || endpoint.hostname !== "127.0.0.1" || !endpoint.port ||
          !/^\/[a-f0-9]{32}$/.test(endpoint.pathname) || endpoint.username || endpoint.password || endpoint.search || endpoint.hash) {
        throw new Error("The Guest returned an invalid browser endpoint")
      }
      const browser = await chromium.connectOverCDP(endpoint.href, { timeout: timeoutMs })
      signal?.throwIfAborted()
      browser.on("disconnected", abort)
      return browser
    } catch (error) {
      abort()
      signal?.throwIfAborted()
      throw error
    } finally {
      lines.close()
    }
  }
}
