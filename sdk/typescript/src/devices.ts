import type { Client, PageOptions, WriteOptions } from "./index.js"
import { checkedInteger } from "./streaming.js"

export interface DeviceMetadata {
  label: string
  platform: string
  client_version: string
}

export interface DeviceAuthorization extends DeviceMetadata {
  authorization_id: string
  state: "pending" | "approved" | "denied" | "cancelled" | "expired" | "consumed"
  expires_at: string
  device_id?: string
}

export interface DeviceAuthorizationStart extends DeviceAuthorization {
  user_code: string
  verification_uri: string
  poll_interval_seconds: number
}

export interface Device extends DeviceMetadata {
  device_id: string
  credential_id: string
  revision: number
  state: string
  enabled: boolean
  connected: boolean
  capabilities: string[]
  created_at: string
  last_seen_at: string
  expires_at: string
  revoked_at?: string
}

export interface DeviceExchange { device: Device; credential: string }

/** Generate an enrollment proof and its public challenge. Keep the proof with the requesting client. */
export async function createDeviceExchangeProof(): Promise<{ proof: string; challenge: string }> {
  const random = crypto.getRandomValues(new Uint8Array(32))
  const proof = btoa(String.fromCharCode(...random)).replace(/=/g, "").replace(/\+/g, "-").replace(/\//g, "_")
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(proof))
  const challenge = Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, "0")).join("")
  return { proof, challenge }
}


const authorizations = "auth/device-authorizations"
const authorization = (id: string) => authorizations + "/" + encodeURIComponent(id)
const device = (id: string) => "devices/" + encodeURIComponent(id)

export class DevicesResource {
  constructor(private readonly client: Client) {}

  list(signal?: AbortSignal) { return this.client.pages<Device>("devices", 100, signal) }
  listPage(options?: PageOptions) { return this.client.page<Device>("devices", options) }
  get(id: string, signal?: AbortSignal) { return this.client.get<Device>(device(id), signal) }

  async revoke(id: string, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.get(id, options.signal)).revision
    return this.client.mutate<Device>(device(id), {}, { ...options, method: "DELETE", revision })
  }

  start(metadata: DeviceMetadata, exchangeChallenge: string, signal?: AbortSignal) {
    return this.post<DeviceAuthorizationStart>(authorizations, { ...metadata, exchange_challenge: exchangeChallenge }, signal)
  }

  status(id: string, exchangeProof: string, signal?: AbortSignal) {
    return this.post<DeviceAuthorization>(authorization(id) + "/status", { exchange_proof: exchangeProof }, signal)
  }

  cancel(id: string, exchangeProof: string, signal?: AbortSignal) {
    return this.post<DeviceAuthorization>(authorization(id) + "/cancel", { exchange_proof: exchangeProof }, signal)
  }

  exchange(id: string, exchangeProof: string, signal?: AbortSignal) {
    return this.post<DeviceExchange>(authorization(id) + "/exchange", { exchange_proof: exchangeProof }, signal)
  }

  /** Review using the same-origin browser session and its CSRF token. */
  async review(id: string, userCode: string, signal?: AbortSignal) {
    await this.client.control(signal)
    return this.post<DeviceAuthorization>(authorization(id) + "/review", { user_code: userCode }, signal)
  }

  decide(id: string, userCode: string, decision: "approve" | "deny", options?: WriteOptions) {
    return this.client.mutate<DeviceAuthorization>(authorization(id) + "/decision", {
      user_code: userCode, decision: decision === "approve" ? "approved" : "denied",
    }, { ...options, method: "POST" })
  }

  private async post<T>(path: string, body: object, signal?: AbortSignal): Promise<T> {
    const response = await this.client.response(path, {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body), signal,
    })
    return response.json()
  }
}

export interface GuestGrantSpec {
  source_machine_id: string
  action: "machine.list" | "machine.read" | "machine.create" | "machine.fork" | "machine.delete" |
    "machine.exec" | "machine.task" | "machine.files" | "local_bridge.read" | "credential_proxy.use" | "git.credentials.use"
  target_machine_id?: string
  expires_at: string
  maximum_uses: number
  maximum_concurrent?: number
  proxy_id?: string
  limits?: {
    max_children?: number
    max_total_memory_mib?: number
    create?: { template_id: string; runtime_instance_id: string; cpu_count: number; memory_mib: number; network_id?: string }
    child_identity_uses?: number
    max_bridge_result_bytes?: number
  }
  automatic?: boolean
  scope?: "target" | "self" | "created" | "self_and_created"
}

export interface GuestGrant extends GuestGrantSpec {
  grant_id: string
  revision: number
  used_count: number
  revoked_at?: string
}

export class GuestGrantsResource {
  constructor(private readonly client: Client) {}

  list(signal?: AbortSignal) { return this.client.pages<GuestGrant>("guest-grants", 100, signal) }
  listPage(options?: PageOptions) { return this.client.page<GuestGrant>("guest-grants", options) }

  create(spec: GuestGrantSpec, options?: WriteOptions) {
    return this.client.mutate<Pick<GuestGrant, "grant_id" | "revision">>("guest-grants", spec, { ...options, method: "POST" })
  }

  credential(id: string, ttlSeconds: number, options?: WriteOptions) {
    checkedInteger(ttlSeconds, "ttlSeconds", 1, 600)
    return this.client.mutate<{ grant_id: string; status: "issued"; token?: string }>(
      "guest-grants/" + encodeURIComponent(id) + "/credential", { ttl_seconds: ttlSeconds }, { ...options, method: "POST" })
  }

  revoke(id: string, revision: number, options?: WriteOptions) {
    return this.client.mutate<{ grant_id: string; status: "revoked"; revision: number }>(
      "guest-grants/" + encodeURIComponent(id), {}, { ...options, method: "DELETE", revision })
  }
}
