import type { Client, WriteOptions } from "./index.js";
export type CredentialAccountKind = "git" | "model";
export type CredentialAccountProvider = "github" | "codex" | "claude" | "antigravity";
export interface CredentialAccount {
    kind: CredentialAccountKind;
    provider: CredentialAccountProvider;
    account_id: string;
    auth_type: string;
    alias: string;
    identity?: string;
    scopes: string[] | null;
    commit_name?: string;
    commit_email?: string;
    revision: number;
    status: string;
    expires_at?: string;
    updated_at: string;
}
export interface CredentialAccountCapabilities {
    kind: CredentialAccountKind;
    provider: CredentialAccountProvider;
    auth_types: string[];
    guest_login: string;
    browser_login: string;
    refresh: string;
    managed_use: string;
    managed_subscription?: string;
    reason_code?: string;
    message?: string;
}
export interface CredentialAccountInput {
    alias: string;
    token?: string;
    commit_name?: string;
    commit_email?: string;
    expires_at?: string;
}
export type CredentialAccountSelection = {
    revision: number;
} & ({
    mode: "account";
    account_id: string;
} | {
    mode: "inherit" | "guest";
    account_id?: never;
});
export type CredentialAccountSelectionView = CredentialAccountSelection & {
    effective: {
        source: string;
        account?: CredentialAccount;
    };
};
type GitHubLoginMetadata = Pick<CredentialAccountInput, "alias" | "commit_name" | "commit_email">;
export type GitHubLoginInput = (GitHubLoginMetadata & {
    account_id?: never;
    revision?: 0;
}) | (GitHubLoginMetadata & {
    account_id: string;
    revision: number;
}) | {
    account_id: string;
    revision: number;
    alias?: never;
    commit_name?: never;
    commit_email?: never;
};
export interface GitHubLogin {
    login_id: string;
    authorization_url?: string;
    status: string;
    account_id?: string;
    expires_at: string;
}
export declare class CredentialAccountsResource {
    private readonly client;
    constructor(client: Client);
    list(kind: CredentialAccountKind, provider: CredentialAccountProvider, signal?: AbortSignal): Promise<CredentialAccount[]>;
    get(kind: CredentialAccountKind, provider: CredentialAccountProvider, id: string, signal?: AbortSignal): Promise<CredentialAccount>;
    capabilities(kind: CredentialAccountKind, provider: CredentialAccountProvider, signal?: AbortSignal): Promise<CredentialAccountCapabilities>;
    create(kind: CredentialAccountKind, provider: CredentialAccountProvider, input: CredentialAccountInput, options?: WriteOptions): Promise<CredentialAccount>;
    update(kind: CredentialAccountKind, provider: CredentialAccountProvider, id: string, input: CredentialAccountInput, options?: WriteOptions): Promise<CredentialAccount>;
    delete(kind: CredentialAccountKind, provider: CredentialAccountProvider, id: string, options?: WriteOptions): Promise<void>;
    getSelection(kind: CredentialAccountKind, provider: CredentialAccountProvider, machineId?: string, signal?: AbortSignal): Promise<CredentialAccountSelectionView>;
    setSelection(kind: CredentialAccountKind, provider: CredentialAccountProvider, input: CredentialAccountSelection, { machineId, ...options }?: WriteOptions & {
        machineId?: string;
    }): Promise<CredentialAccountSelection>;
    startGitHubLogin(input: GitHubLoginInput, options?: WriteOptions): Promise<GitHubLogin>;
    gitHubLogin(id: string, signal?: AbortSignal): Promise<GitHubLogin>;
}
export {};
