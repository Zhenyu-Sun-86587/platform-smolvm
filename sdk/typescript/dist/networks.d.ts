import type { Client, NetworkDefaults, Operation, Service, ServiceSpec, WriteOptions } from "./index.js";
import type { PageOptions } from "./resources.js";
export interface MachineNetworkPolicy {
    machine_id: string;
    networks: string[];
    policy_revision: number;
    applied_revision: number;
    status: "pending" | "applied" | "superseded";
}
export interface MachineEgressAllowlist {
    entries: string[];
    revision: number;
    available: boolean;
}
export declare class NetworksResource {
    private readonly client;
    constructor(client: Client);
    list(signal?: AbortSignal): AsyncGenerator<import("./index.js").PrivateNetwork, any, any>;
    getMachine(id: string, signal?: AbortSignal): Promise<import("./index.js").MachineNetwork>;
    setDefaults(defaults: NetworkDefaults, options?: WriteOptions): Promise<NetworkDefaults & {
        revision: number;
    }>;
    membership(id: string, signal?: AbortSignal): Promise<MachineNetworkPolicy>;
    replaceMembership(id: string, labels: string[], options: WriteOptions & {
        revision: number;
    }): Promise<MachineNetworkPolicy>;
    getEgressAllowlist(id: string, signal?: AbortSignal): Promise<MachineEgressAllowlist>;
    setEgressAllowlist(id: string, entries: readonly string[], options: WriteOptions & {
        revision: number;
    }): Promise<Operation>;
}
export declare class ServicesResource {
    private readonly client;
    constructor(client: Client);
    list(id: string, signal?: AbortSignal): AsyncGenerator<Service, any, any>;
    listPage(id: string, options?: PageOptions): Promise<import("./index.js").Page<Service>>;
    get(id: string, signal?: AbortSignal): Promise<Service>;
    create(id: string, spec: ServiceSpec, options?: WriteOptions): Promise<Operation>;
    update(id: string, patch: Partial<ServiceSpec>, options: WriteOptions & {
        revision: number;
    }): Promise<Operation>;
    remove(id: string, options: WriteOptions & {
        revision: number;
    }): Promise<Operation>;
}
export type DefaultProxyMode = {
    https_mode: "auto";
} | {
    https_mode: "manual";
    https_port: number;
    https_protocol?: "http" | "https";
};
export declare class ProxiesResource {
    private readonly client;
    constructor(client: Client);
    getDefault(id: string, signal?: AbortSignal): Promise<{
        url?: string;
        priority_ports: number[];
        fallback_port: number;
        upstream_readiness: string;
        configured_port?: number;
        selected_service?: string;
        probe?: {
            observed_port?: number;
            observed_protocol?: string;
            last_probe: string;
            probe_error?: string;
        };
    }>;
    setDefault(id: string, mode: DefaultProxyMode, options: WriteOptions & {
        revision: number;
    }): Promise<import("./machine-ingress.js").IngressSettings>;
    list(id: string, signal?: AbortSignal): AsyncGenerator<Service, void, unknown>;
    create(id: string, spec: ServiceSpec & {
        protocol: "http" | "https";
    }, options?: WriteOptions): Promise<Operation>;
    get(id: string, signal?: AbortSignal): Promise<Service>;
    update(id: string, patch: Partial<ServiceSpec> & {
        protocol?: "http" | "https";
    }, options: WriteOptions & {
        revision: number;
    }): Promise<Operation>;
    remove(id: string, options: WriteOptions & {
        revision: number;
    }): Promise<Operation>;
}
