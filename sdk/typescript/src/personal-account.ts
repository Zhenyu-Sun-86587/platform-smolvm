import type { BootMode, Client, WriteOptions } from "./index.js"

export interface PersonalAccount {
  principal_id: string
  username: string
  installation_id: string
  device_id?: string
  can_link_ssh_key: boolean
  scope: { access: "read" | "manage" | "tunnel"; machine_id?: string }
}

export interface AccountTemplate {
  template_id: string
  name: string
  version: number
  image_digest: string
  boot_mode: BootMode
  boot_mode_explicit: boolean
  verified_at?: string
}

export interface AccountPlacement {
  default_system_mode: "auto" | "explicit_runtime"
  remote_system_modes: ("auto" | "pinned")[]
  local_runtime_ids: string[]
  runtime_profiles_path: string
  workers: {
    worker_id: string
    desired_mode: string
    observed_status: string
    ready_system_runtime_ids: string[]
    reason?: string
    runtime_rejections?: { worker_id: string; runtime_instance_id?: string; reason: string }[]
  }[]
  route_domains: { route_domain_id: string; network_id: string; worker_ids: string[] }[]
}

export interface AccountConfig {
  default_template_id: string | null
  default_zone: string | null
  default_boot_mode: BootMode
  requires_template: boolean
  templates: AccountTemplate[]
  placement: AccountPlacement
}

export interface AccountSSHKey {
  id: string
  device_id: string
  public_key: string
  revision: number
  replaced_id?: string
}

export class AccountResource {
  constructor(private readonly client: Client) {}
  get(signal?: AbortSignal) { return this.client.get<PersonalAccount>("account", signal) }
  usage(signal?: AbortSignal) { return this.client.getSystemMetrics(signal) }
  config(signal?: AbortSignal) { return this.client.get<AccountConfig>("account/config", signal) }
  sshKey(signal?: AbortSignal) { return this.client.get<AccountSSHKey>("account/ssh-key", signal) }
  linkSshKey(publicKey: string, options: Pick<WriteOptions, "intent" | "signal"> = {}) {
    return this.client.mutate<AccountSSHKey>("account/ssh-key", { public_key: publicKey }, { ...options, method: "PUT" })
  }
}
