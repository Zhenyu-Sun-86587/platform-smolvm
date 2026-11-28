import type { Client } from "./index.js"

const guestLocalBridgePath = "guest/local-bridge"

export interface GuestLocalBridgeDevice {
  device_id: string
  label: string
  platform?: string
  client_version?: string
  capabilities: string[]
  enabled: boolean
  connected: boolean
  last_seen_at?: string
}

export interface GuestLocalBridgeDevices {
  devices: GuestLocalBridgeDevice[]
  default_device_id?: string
  source_device_id?: string
  source_binding?: "bound" | "unbound"
}

export interface GuestLocalBridgeRequest {
  request_id: string
  type: "file_list" | "file_read" | "clipboard_png"
  expires_at: string
  device?: string
  share?: string
  head?: number
  tail?: number
  range?: string
}

export interface GuestLocalBridgeReceipt {
  request_id: string
  state: string
  device_id?: string
  source_device_id?: string
  source_binding?: "bound" | "unbound"
  grant_id?: string
  expires_at?: string
  last_known_state?: string
  error_code?: string
}

export interface GuestLocalBridgeReadOptions {
  grantId?: string
  signal?: AbortSignal
}

function requestPath(requestId: string) {
  if (!/^br_[0-9a-f]{32}$/.test(requestId)) throw new Error("Invalid bridge request ID")
  return guestLocalBridgePath + "/requests/" + requestId
}

function grantHeaders(grantId?: string) {
  return grantId ? { "X-Guest-Bridge-Grant": grantId } : undefined
}

export class GuestLocalBridgeResource {
  constructor(private readonly client: Client) {}

  devices(signal?: AbortSignal) {
    return this.client.get<GuestLocalBridgeDevices>(guestLocalBridgePath + "/devices", signal)
  }

  async submit(request: GuestLocalBridgeRequest, signal?: AbortSignal): Promise<GuestLocalBridgeReceipt> {
    requestPath(request.request_id)
    const response = await this.client.response(guestLocalBridgePath + "/requests", {
      method: "POST", signal, headers: { "Content-Type": "application/json" }, body: JSON.stringify(request),
    })
    const receipt = await response.json() as GuestLocalBridgeReceipt
    if (response.status !== 202 || receipt.request_id !== request.request_id || !receipt.device_id) {
      throw new Error("Guest relay returned an invalid local bridge receipt")
    }
    return receipt
  }

  async receipt(requestId: string, { grantId, signal }: GuestLocalBridgeReadOptions = {}): Promise<GuestLocalBridgeReceipt> {
    const response = await this.client.response(requestPath(requestId) + "/receipt", {
      signal, headers: grantHeaders(grantId),
    })
    const receipt = await response.json() as GuestLocalBridgeReceipt
    if (receipt.request_id !== requestId) throw new Error("Guest relay returned an invalid local bridge receipt")
    return receipt
  }

  /** The original result is 202 while pending and a byte stream at 200. */
  result(requestId: string, { grantId, signal }: GuestLocalBridgeReadOptions = {}): Promise<Response> {
    return this.client.response(requestPath(requestId), { signal, headers: grantHeaders(grantId) })
  }
}
