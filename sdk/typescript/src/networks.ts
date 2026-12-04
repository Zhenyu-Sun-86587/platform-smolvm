import { machine, service } from "./index.js"
import type { Client, NetworkDefaults, Operation, Service, ServiceSpec, WriteOptions } from "./index.js"
import type { PageOptions } from "./resources.js"

export interface MachineNetworkPolicy {
  machine_id: string
  networks: string[]
  policy_revision: number
  applied_revision: number
  status: "pending" | "applied" | "superseded"
}

export interface MachineEgressAllowlist {
  entries: string[]
  revision: number
  available: boolean
}

export class NetworksResource {
  constructor(private readonly client: Client) {}

  list(signal?: AbortSignal) { return this.client.listPrivateNetworks(signal) }
  getMachine(id: string, signal?: AbortSignal) { return this.client.getMachineNetwork(id, signal) }
  setDefaults(defaults: NetworkDefaults, options?: WriteOptions) { return this.client.setNetworkDefaults(defaults, options) }
  membership(id: string, signal?: AbortSignal) {
    return this.client.get<MachineNetworkPolicy>(machine(id) + "/networks", signal)
  }

  replaceMembership(id: string, labels: string[], options: WriteOptions & { revision: number }) {
    return this.client.mutate<MachineNetworkPolicy>(machine(id) + "/networks",
      { networks: labels }, { ...options, method: "PUT" })
  }

  getEgressAllowlist(id: string, signal?: AbortSignal) {
    return this.client.get<MachineEgressAllowlist>(machine(id) + "/egress-allowlist", signal)
  }

  setEgressAllowlist(id: string, entries: readonly string[], options: WriteOptions & { revision: number }) {
    return this.client.mutate<Operation>(machine(id) + "/egress-allowlist", { entries }, { ...options, method: "PUT" })
  }
}

export class ServicesResource {
  constructor(private readonly client: Client) {}

  list(id: string, signal?: AbortSignal) { return this.client.listServices(id, signal) }
  listPage(id: string, options?: PageOptions) { return this.client.page<Service>(machine(id) + "/services", options) }
  get(id: string, signal?: AbortSignal) { return this.client.getService(id, signal) }
  create(id: string, spec: ServiceSpec, options?: WriteOptions) { return this.client.expose(id, spec, options) }

  update(id: string, patch: Partial<ServiceSpec>, options: WriteOptions & { revision: number }) {
    return this.client.mutate<Operation>(service(id), patch, { ...options, method: "PATCH" })
  }

  remove(id: string, options: WriteOptions & { revision: number }) {
    return this.client.mutate<Operation>(service(id), {}, { ...options, method: "DELETE" })
  }
}

export type DefaultProxyMode = { https_mode: "auto" } | {
  https_mode: "manual"; https_port: number; https_protocol?: "http" | "https";
}

export class ProxiesResource {
  constructor(private readonly client: Client) {}

  async getDefault(id: string, signal?: AbortSignal) {
    return (await this.client.ingress.get(id, signal)).default_https
  }

  setDefault(id: string, mode: DefaultProxyMode, options: WriteOptions & { revision: number }) {
    return this.client.ingress.configure(id, mode, options)
  }

  async *list(id: string, signal?: AbortSignal) {
    for await (const proxy of this.client.services.list(id, signal)) {
      if (isHTTPProxy(proxy)) yield proxy
    }
  }

  create(id: string, spec: ServiceSpec & { protocol: "http" | "https" }, options?: WriteOptions) {
    return this.client.services.create(id, spec, options)
  }

  async get(id: string, signal?: AbortSignal) {
    const proxy = await this.client.services.get(id, signal)
    if (!isHTTPProxy(proxy)) throw new TypeError("The selected service is not an HTTP proxy")
    return proxy
  }

  update(id: string, patch: Partial<ServiceSpec> & { protocol?: "http" | "https" },
    options: WriteOptions & { revision: number }) {
    return this.client.services.update(id, patch, options)
  }

  remove(id: string, options: WriteOptions & { revision: number }) {
    return this.client.services.remove(id, options)
  }
}

function isHTTPProxy(service: Service): boolean {
  return service.protocol === "http" || service.protocol === "https"
}
