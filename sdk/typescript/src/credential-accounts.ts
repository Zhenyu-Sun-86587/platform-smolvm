import { machine } from "./index.js"
import type { Client, WriteOptions } from "./index.js"

export type CredentialAccountKind = "git" | "model"
export type CredentialAccountProvider = "github" | "codex" | "claude" | "antigravity"

export interface CredentialAccount {
  kind: CredentialAccountKind
  provider: CredentialAccountProvider
  account_id: string
  auth_type: string
  alias: string
  identity?: string
  scopes: string[] | null
  commit_name?: string
  commit_email?: string
  revision: number
  status: string
  expires_at?: string
  updated_at: string
}

export interface CredentialAccountCapabilities {
  kind: CredentialAccountKind
  provider: CredentialAccountProvider
  auth_types: string[]
  guest_login: string
  browser_login: string
  refresh: string
  managed_use: string
  managed_subscription?: string
  reason_code?: string
  message?: string
}

export interface CredentialAccountInput {
  alias: string
  token?: string
  commit_name?: string
  commit_email?: string
  expires_at?: string
}

export type CredentialAccountSelection = { revision: number } & (
  { mode: "account"; account_id: string } | { mode: "inherit" | "guest"; account_id?: never }
)

export type CredentialAccountSelectionView = CredentialAccountSelection & {
  effective: { source: string; account?: CredentialAccount }
}

type GitHubLoginMetadata = Pick<CredentialAccountInput, "alias" | "commit_name" | "commit_email">
export type GitHubLoginInput =
  | (GitHubLoginMetadata & { account_id?: never; revision?: 0 })
  | (GitHubLoginMetadata & { account_id: string; revision: number })
  | { account_id: string; revision: number; alias?: never; commit_name?: never; commit_email?: never }

export interface GitHubLogin {
  login_id: string
  authorization_url?: string
  status: string
  account_id?: string
  expires_at: string
}

const collection = (kind: CredentialAccountKind, provider: CredentialAccountProvider) =>
  "credential-accounts/" + encodeURIComponent(kind) + "/" + encodeURIComponent(provider)
const item = (kind: CredentialAccountKind, provider: CredentialAccountProvider, id: string) =>
  collection(kind, provider) + "/" + encodeURIComponent(id)
const selection = (kind: CredentialAccountKind, provider: CredentialAccountProvider, machineId?: string) =>
  (machineId === undefined ? "" : machine(machineId) + "/") +
  "credential-account-selections/" + encodeURIComponent(kind) + "/" + encodeURIComponent(provider)
const githubLogins = "credential-accounts/git/github/oauth-logins"

export class CredentialAccountsResource {
  constructor(private readonly client: Client) {}

  async list(kind: CredentialAccountKind, provider: CredentialAccountProvider, signal?: AbortSignal) {
    return (await this.client.get<{ accounts: CredentialAccount[] }>(collection(kind, provider), signal)).accounts
  }

  get(kind: CredentialAccountKind, provider: CredentialAccountProvider, id: string, signal?: AbortSignal) {
    return this.client.get<CredentialAccount>(item(kind, provider, id), signal)
  }

  capabilities(kind: CredentialAccountKind, provider: CredentialAccountProvider, signal?: AbortSignal) {
    return this.client.get<CredentialAccountCapabilities>(collection(kind, provider) + "/capabilities", signal)
  }

  create(kind: CredentialAccountKind, provider: CredentialAccountProvider, input: CredentialAccountInput, options?: WriteOptions) {
    return this.client.mutate<CredentialAccount>(collection(kind, provider), input, { ...options, method: "POST" })
  }

  async update(kind: CredentialAccountKind, provider: CredentialAccountProvider, id: string,
    input: CredentialAccountInput, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.get(kind, provider, id, options.signal)).revision
    return this.client.mutate<CredentialAccount>(item(kind, provider, id), input, { ...options, method: "PUT", revision })
  }

  async delete(kind: CredentialAccountKind, provider: CredentialAccountProvider, id: string, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.get(kind, provider, id, options.signal)).revision
    return this.client.mutate<void>(item(kind, provider, id), {}, { ...options, method: "DELETE", revision })
  }

  getSelection(kind: CredentialAccountKind, provider: CredentialAccountProvider, machineId?: string, signal?: AbortSignal) {
    return this.client.get<CredentialAccountSelectionView>(selection(kind, provider, machineId), signal)
  }

  setSelection(kind: CredentialAccountKind, provider: CredentialAccountProvider,
    input: CredentialAccountSelection, { machineId, ...options }: WriteOptions & { machineId?: string } = {}) {
    return this.client.mutate<CredentialAccountSelection>(selection(kind, provider, machineId), input,
      { ...options, method: "PUT" })
  }

  startGitHubLogin(input: GitHubLoginInput, options?: WriteOptions) {
    return this.client.mutate<GitHubLogin>(githubLogins, input, { ...options, method: "POST" })
  }

  gitHubLogin(id: string, signal?: AbortSignal) {
    return this.client.get<GitHubLogin>(githubLogins + "/" + encodeURIComponent(id), signal)
  }
}
