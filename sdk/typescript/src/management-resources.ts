import type { Client, Token, TokenSpec, WriteOptions } from "./index.js"
import type { AccountPlacement } from "./personal-account.js"
import type { PageOptions } from "./resources.js"

export class RegionsResource {
  constructor(private readonly client: Client) {}

  async list(signal?: AbortSignal): Promise<AccountPlacement & { default_zone: string | null }> {
    const { default_zone, placement } = await this.client.account.config(signal)
    return { default_zone, ...placement }
  }
}

export class ApiKeysResource {
  constructor(private readonly client: Client) {}

  list(signal?: AbortSignal) { return this.client.listTokens(signal) }
  listPage(options?: PageOptions) { return this.client.page<Token>("tokens", options) }
  create(spec: TokenSpec, options?: WriteOptions) { return this.client.issueToken(spec, options) }
  delete(id: string, revision: number, options?: WriteOptions) { return this.client.revokeToken(id, revision, options) }
}

export class DisksResource {
  constructor(private readonly client: Client) {}

  list: Client["listVolumes"] = (...args) => this.client.listVolumes(...args)
  listPage(options?: PageOptions) { return this.client.page<Awaited<ReturnType<Client["getVolume"]>>>("volumes", options) }
  get: Client["getVolume"] = (...args) => this.client.getVolume(...args)
  create: Client["createVolume"] = (...args) => this.client.createVolume(...args)
  grow: Client["growVolume"] = (...args) => this.client.growVolume(...args)
  delete: Client["deleteVolume"] = (...args) => this.client.deleteVolume(...args)
  listSnapshots: Client["listVolumeSnapshots"] = (...args) => this.client.listVolumeSnapshots(...args)
  getSnapshot: Client["getVolumeSnapshot"] = (...args) => this.client.getVolumeSnapshot(...args)
  createSnapshot: Client["createVolumeSnapshot"] = (...args) => this.client.createVolumeSnapshot(...args)
  deleteSnapshot: Client["deleteVolumeSnapshot"] = (...args) => this.client.deleteVolumeSnapshot(...args)
  cloneSnapshot: Client["cloneVolumeSnapshot"] = (...args) => this.client.cloneVolumeSnapshot(...args)
  listAttachments: Client["listVolumeAttachments"] = (...args) => this.client.listVolumeAttachments(...args)
  attach: Client["attachVolume"] = (...args) => this.client.attachVolume(...args)
  detach: Client["detachVolume"] = (...args) => this.client.detachVolume(...args)
}
