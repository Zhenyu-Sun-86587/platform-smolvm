import { machine } from "./index.js";
const collection = (kind, provider) => "credential-accounts/" + encodeURIComponent(kind) + "/" + encodeURIComponent(provider);
const item = (kind, provider, id) => collection(kind, provider) + "/" + encodeURIComponent(id);
const selection = (kind, provider, machineId) => (machineId === undefined ? "" : machine(machineId) + "/") +
    "credential-account-selections/" + encodeURIComponent(kind) + "/" + encodeURIComponent(provider);
const githubLogins = "credential-accounts/git/github/oauth-logins";
export class CredentialAccountsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    async list(kind, provider, signal) {
        return (await this.client.get(collection(kind, provider), signal)).accounts;
    }
    get(kind, provider, id, signal) {
        return this.client.get(item(kind, provider, id), signal);
    }
    capabilities(kind, provider, signal) {
        return this.client.get(collection(kind, provider) + "/capabilities", signal);
    }
    create(kind, provider, input, options) {
        return this.client.mutate(collection(kind, provider), input, { ...options, method: "POST" });
    }
    async update(kind, provider, id, input, options = {}) {
        const revision = options.revision ?? (await this.get(kind, provider, id, options.signal)).revision;
        return this.client.mutate(item(kind, provider, id), input, { ...options, method: "PUT", revision });
    }
    async delete(kind, provider, id, options = {}) {
        const revision = options.revision ?? (await this.get(kind, provider, id, options.signal)).revision;
        return this.client.mutate(item(kind, provider, id), {}, { ...options, method: "DELETE", revision });
    }
    getSelection(kind, provider, machineId, signal) {
        return this.client.get(selection(kind, provider, machineId), signal);
    }
    setSelection(kind, provider, input, { machineId, ...options } = {}) {
        return this.client.mutate(selection(kind, provider, machineId), input, { ...options, method: "PUT" });
    }
    startGitHubLogin(input, options) {
        return this.client.mutate(githubLogins, input, { ...options, method: "POST" });
    }
    gitHubLogin(id, signal) {
        return this.client.get(githubLogins + "/" + encodeURIComponent(id), signal);
    }
}
