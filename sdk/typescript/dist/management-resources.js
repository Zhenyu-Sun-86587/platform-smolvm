export class RegionsResource {
    client;
    constructor(client) {
        this.client = client;
    }
    async list(signal) {
        const { default_zone, placement } = await this.client.account.config(signal);
        return { default_zone, ...placement };
    }
}
export class ApiKeysResource {
    client;
    constructor(client) {
        this.client = client;
    }
    list(signal) { return this.client.listTokens(signal); }
    listPage(options) { return this.client.page("tokens", options); }
    create(spec, options) { return this.client.issueToken(spec, options); }
    delete(id, revision, options) { return this.client.revokeToken(id, revision, options); }
}
export class DisksResource {
    client;
    constructor(client) {
        this.client = client;
    }
    list = (...args) => this.client.listVolumes(...args);
    listPage(options) { return this.client.page("volumes", options); }
    get = (...args) => this.client.getVolume(...args);
    create = (...args) => this.client.createVolume(...args);
    grow = (...args) => this.client.growVolume(...args);
    delete = (...args) => this.client.deleteVolume(...args);
    listSnapshots = (...args) => this.client.listVolumeSnapshots(...args);
    getSnapshot = (...args) => this.client.getVolumeSnapshot(...args);
    createSnapshot = (...args) => this.client.createVolumeSnapshot(...args);
    deleteSnapshot = (...args) => this.client.deleteVolumeSnapshot(...args);
    cloneSnapshot = (...args) => this.client.cloneVolumeSnapshot(...args);
    listAttachments = (...args) => this.client.listVolumeAttachments(...args);
    attach = (...args) => this.client.attachVolume(...args);
    detach = (...args) => this.client.detachVolume(...args);
}
