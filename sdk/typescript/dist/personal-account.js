export class AccountResource {
    client;
    constructor(client) {
        this.client = client;
    }
    get(signal) { return this.client.get("account", signal); }
    usage(signal) { return this.client.getSystemMetrics(signal); }
    config(signal) { return this.client.get("account/config", signal); }
    sshKey(signal) { return this.client.get("account/ssh-key", signal); }
    linkSshKey(publicKey, options = {}) {
        return this.client.mutate("account/ssh-key", { public_key: publicKey }, { ...options, method: "PUT" });
    }
}
