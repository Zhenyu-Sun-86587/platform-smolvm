import type { Client, Token, TokenSpec, WriteOptions } from "./index.js";
import type { AccountPlacement } from "./personal-account.js";
import type { PageOptions } from "./resources.js";
export declare class RegionsResource {
    private readonly client;
    constructor(client: Client);
    list(signal?: AbortSignal): Promise<AccountPlacement & {
        default_zone: string | null;
    }>;
}
export declare class ApiKeysResource {
    private readonly client;
    constructor(client: Client);
    list(signal?: AbortSignal): AsyncGenerator<Token, any, any>;
    listPage(options?: PageOptions): Promise<import("./index.js").Page<Token>>;
    create(spec: TokenSpec, options?: WriteOptions): Promise<Token>;
    delete(id: string, revision: number, options?: WriteOptions): Promise<{
        token_id: string;
        revision: number;
        status: "revoked";
    }>;
}
export declare class DisksResource {
    private readonly client;
    constructor(client: Client);
    list: Client["listVolumes"];
    listPage(options?: PageOptions): Promise<import("./index.js").Page<import("./index.js").Volume>>;
    get: Client["getVolume"];
    create: Client["createVolume"];
    grow: Client["growVolume"];
    delete: Client["deleteVolume"];
    listSnapshots: Client["listVolumeSnapshots"];
    getSnapshot: Client["getVolumeSnapshot"];
    createSnapshot: Client["createVolumeSnapshot"];
    deleteSnapshot: Client["deleteVolumeSnapshot"];
    cloneSnapshot: Client["cloneVolumeSnapshot"];
    listAttachments: Client["listVolumeAttachments"];
    attach: Client["attachVolume"];
    detach: Client["detachVolume"];
}
