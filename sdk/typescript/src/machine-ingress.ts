import type { Client, WriteOptions } from "./index.js"

export type IngressSettings = {
  revision: number
  https_mode: "auto" | "manual"
  https_port: number
  https_protocol: "" | "http" | "https"
  ssh_enabled: boolean
  bot_protection: "on" | "sleep_only" | "off"
}

export type RawProtocol = "tcp" | "udp"
export type RawIngress = {
  mapping_id: string
  guest_port: number
  public_port: number
  public_endpoint: string
  protocols: RawProtocol[]
  revision: number
  worker_id: string
  execution_epoch: number
  binding_generation: number
  wake_support: "none"
  state: Partial<Record<RawProtocol, { listener: string; upstream: string; last_error: string }>>
}

export type DNSRecord = { name: string; type: "CNAME"; value: string }
export type DomainPlan = { host: string; issuance: "local_ca" | "acme"; dns_records: DNSRecord[]; confirmation_required: boolean; proxy_subdomains?: boolean }
export type MachineDomain = {
  domain_id: string
  host: string
  revision: number
  proxy_subdomains?: boolean
  state: "pending_dns" | "pending_certificate" | "active" | "error"
  dns_records: DNSRecord[]
  checked_at: string | null
  expires_at: string | null
  error_stage: string
  reason: string
  renewal_status: string
}

export type MachineIngress = {
  settings: IngressSettings
  default_https: {
    url?: string
    priority_ports: number[]
    fallback_port: number
    upstream_readiness: string
    configured_port?: number
    selected_service?: string
    probe?: { observed_port?: number; observed_protocol?: string; last_probe: string; probe_error?: string }
  }
  raw_ports: RawIngress[]
  domains: MachineDomain[]
  raw_available: boolean
  domains_available: boolean
  bot_protection_available: boolean
}

export const machineIngressPath = (machine: string) => `machines/${encodeURIComponent(machine)}/ingress`

export function machineIngress(client: Client, machine: string) {
  const path = machineIngressPath(machine)
  const raw = (port: number) => `${path}/raw/${port}`
  const domain = (host: string) => `${path}/domains/${encodeURIComponent(host)}`
  return {
    get: (signal?: AbortSignal) => client.get<MachineIngress>(path, signal),
    settings: (body: Partial<Omit<IngressSettings, "revision">>, options: WriteOptions & { revision: number }) =>
      client.mutate<IngressSettings>(path + "/settings", body, { ...options, method: "PUT" }),
    raw: {
      set: (port: number, protocols: RawProtocol[] = ["tcp"], options?: WriteOptions) =>
        client.mutate<Pick<RawIngress, "mapping_id" | "guest_port" | "public_port" | "protocols" | "revision">>(
          raw(port), { protocols }, { ...options, method: "PUT" }),
      remove: (port: number, options: WriteOptions & { revision: number }) =>
        client.mutate<Pick<RawIngress, "mapping_id" | "guest_port" | "public_port" | "protocols" | "revision"> & { deleted: true }>(raw(port), {}, { ...options, method: "DELETE" }),
    },
    domains: {
      plan: (host: string, signal?: AbortSignal, proxySubdomains = false) =>
        client.get<DomainPlan>(domain(host) + "/plan" + (proxySubdomains ? "?proxy_subdomains=true" : ""), signal),
      confirm: (host: string, options?: WriteOptions & { proxySubdomains?: boolean }) =>
        client.mutate<MachineDomain>(domain(host), { confirm: true, proxy_subdomains: options?.proxySubdomains }, { ...options, method: "PUT" }),
      remove: (host: string, options: WriteOptions & { revision: number }) =>
        client.mutate<MachineDomain & { deleted: true }>(domain(host), {}, { ...options, method: "DELETE" }),
    },
  }
}

export class MachineIngressResource {
  constructor(private readonly client: Client) {}

  get(id: string, signal?: AbortSignal) { return machineIngress(this.client, id).get(signal) }

  configure(id: string, settings: Partial<Omit<IngressSettings, "revision">>,
    options: WriteOptions & { revision: number }) {
    return machineIngress(this.client, id).settings(settings, options)
  }
}

export class PortsResource {
  constructor(private readonly client: Client) {}

  async list(id: string, signal?: AbortSignal) {
    return (await this.client.ingress.get(id, signal)).raw_ports
  }

  publish(id: string, port: number, protocols?: RawProtocol[], options?: WriteOptions) {
    return machineIngress(this.client, id).raw.set(port, protocols, options)
  }

  remove(id: string, port: number, options: WriteOptions & { revision: number }) {
    return machineIngress(this.client, id).raw.remove(port, options)
  }
}

export class DomainsResource {
  constructor(private readonly client: Client) {}

  async list(id: string, signal?: AbortSignal) {
    return (await this.client.ingress.get(id, signal)).domains
  }

  plan(id: string, host: string, signal?: AbortSignal, proxySubdomains = false) {
    return machineIngress(this.client, id).domains.plan(host, signal, proxySubdomains)
  }

  confirm(id: string, host: string, options?: WriteOptions & { proxySubdomains?: boolean }) {
    return machineIngress(this.client, id).domains.confirm(host, options)
  }

  remove(id: string, host: string, options: WriteOptions & { revision: number }) {
    return machineIngress(this.client, id).domains.remove(host, options)
  }
}
