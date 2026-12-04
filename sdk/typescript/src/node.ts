import { createWriteStream, openAsBlob } from "node:fs"
import { mkdtemp, rename, rm } from "node:fs/promises"
import { dirname, join } from "node:path"
import { Readable } from "node:stream"
import { pipeline } from "node:stream/promises"
import { Agent, WebSocket as NodeWebSocket } from "undici"
import { Client } from "./index.js"
import { checkedInteger } from "./streaming.js"
import type { FileUploadOptions } from "./resources.js"
import { combineSignals } from "./transport.js"
import type { ClientOptions } from "./transport.js"

export * from "./index.js"
export * from "./node-guest.js"
export * from "./guest-local-bridge.js"

export interface NodeClientOptions extends ClientOptions {
  /** DNS, TCP and TLS connection deadline. Defaults to 10 seconds. */
  connectTimeoutMs?: number
}

export class NodeClient extends Client {
  private readonly agent?: Agent
  private readonly socketLifetime = new AbortController()
  private readonly bearer: boolean
  private readonly nodeOptions: NodeClientOptions

  constructor(url: string, token?: string, { connectTimeoutMs = 10000, ...options }: NodeClientOptions = {}) {
    checkedInteger(connectTimeoutMs, "connectTimeoutMs", 1, 0x7fffffff)
    const agent = options.fetch ? undefined : new Agent({ connect: { timeout: connectTimeoutMs } })
    super(url, token, {
      ...options,
      fetch: options.fetch ?? ((url, init) => {
        const request: RequestInit & { dispatcher?: Agent } = { ...init, dispatcher: agent }
        return fetch(url, request)
      }),
    })
    this.agent = agent
    this.bearer = !!token
    this.nodeOptions = { ...options, connectTimeoutMs }
  }

  override withOrganization(organization: string): NodeClient {
    return this.copySession(new NodeClient(this.base.origin, this.token, { ...this.nodeOptions, organization }))
  }

  override close() {
    this.socketLifetime.abort()
    super.close()
    void this.agent?.destroy().catch(() => {})
  }

  override async desktopSocket(id: string, signal?: AbortSignal): Promise<WebSocket> {
    if (!this.bearer) return super.desktopSocket(id, signal)
    const lifetime = combineSignals(signal, this.socketLifetime.signal)
    lifetime.throwIfAborted()
    const path = "desktop-sessions/" + encodeURIComponent(id) + "/tunnel"
    const socket = this.socket(path, "sandbox.rfb.v1", (url, protocol, headers) =>
      new NodeWebSocket(url, { protocols: protocol, headers: Object.fromEntries(headers), dispatcher: this.agent }))
    const close = () => socket.close()
    lifetime.addEventListener("abort", close, { once: true })
    socket.addEventListener("close", () => lifetime.removeEventListener("abort", close), { once: true })
    // Undici's MessageEvent declaration differs from the DOM type in its MessagePort array.
    return socket as unknown as WebSocket
  }

  async uploadFromPath(id: string, path: string, filename: string, options?: FileUploadOptions) {
    options?.signal?.throwIfAborted()
    return this.files.upload(id, path, await openAsBlob(filename), options)
  }

  async downloadToPath(id: string, path: string, filename: string, signal?: AbortSignal) {
    const tempDir = await mkdtemp(join(dirname(filename), ".sandbox-download-"))
    const temp = join(tempDir, "file")
    try {
      const response = await this.files.download(id, path, signal)
      if (response.body) {
        await pipeline(Readable.fromWeb(response.body as import("node:stream/web").ReadableStream),
          createWriteStream(temp, { mode: 0o600 }), { signal })
      } else {
        const { writeFile } = await import("node:fs/promises")
        await writeFile(temp, "", { mode: 0o600, signal })
      }
      signal?.throwIfAborted()
      await rename(temp, filename)
    } finally {
      await rm(tempDir, { recursive: true, force: true })
    }
  }
}
