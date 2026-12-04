import type { Client, WriteOptions } from "./index.js";
export type IngressSettings = {
    revision: number;
    https_mode: "auto" | "manual";
    https_port: number;
    https_protocol: "" | "http" | "https";
    ssh_enabled: boolean;
    bot_protection: "on" | "sleep_only" | "off";
};
export type RawProtocol = "tcp" | "udp";
export type RawIngress = {
    mapping_id: string;
    guest_port: number;
    public_port: number;
    public_endpoint: string;
    protocols: RawProtocol[];
    revision: number;
    worker_id: string;
    execution_epoch: number;
    binding_generation: number;
    wake_support: "none";
    state: Partial<Record<RawProtocol, {
        listener: string;
        upstream: string;
        last_error: string;
    }>>;
};
export type DNSRecord = {
    name: string;
    type: "CNAME";
    value: string;
};
export type DomainPlan = {
    host: string;
    issuance: "local_ca" | "acme";
    dns_records: DNSRecord[];
    confirmation_required: boolean;
    proxy_subdomains?: boolean;
};
export type MachineDomain = {
    domain_id: string;
    host: string;
    revision: number;
    proxy_subdomains?: boolean;
    state: "pending_dns" | "pending_certificate" | "active" | "error";
    dns_records: DNSRecord[];
    checked_at: string | null;
    expires_at: string | null;
    error_stage: string;
    reason: string;
    renewal_status: string;
};
export type MachineIngress = {
    settings: IngressSettings;
    default_https: {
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
    };
    raw_ports: RawIngress[];
    domains: MachineDomain[];
    raw_available: boolean;
    domains_available: boolean;
    bot_protection_available: boolean;
};
export declare const machineIngressPath: (machine: string) => string;
export declare function machineIngress(client: Client, machine: string): {
    get: (signal?: AbortSignal) => Promise<MachineIngress>;
    settings: (body: Partial<Omit<IngressSettings, "revision">>, options: WriteOptions & {
        revision: number;
    }) => Promise<IngressSettings>;
    raw: {
        set: (port: number, protocols?: RawProtocol[], options?: WriteOptions) => Promise<Pick<RawIngress, "revision" | "mapping_id" | "guest_port" | "public_port" | "protocols">>;
        remove: (port: number, options: WriteOptions & {
            revision: number;
        }) => Promise<Pick<RawIngress, "revision" | "mapping_id" | "guest_port" | "public_port" | "protocols"> & {
            deleted: true;
        }>;
    };
    domains: {
        plan: (host: string, signal?: AbortSignal, proxySubdomains?: boolean) => Promise<DomainPlan>;
        confirm: (host: string, options?: WriteOptions & {
            proxySubdomains?: boolean;
        }) => Promise<MachineDomain>;
        remove: (host: string, options: WriteOptions & {
            revision: number;
        }) => Promise<MachineDomain & {
            deleted: true;
        }>;
    };
};
export declare class MachineIngressResource {
    private readonly client;
    constructor(client: Client);
    get(id: string, signal?: AbortSignal): Promise<MachineIngress>;
    configure(id: string, settings: Partial<Omit<IngressSettings, "revision">>, options: WriteOptions & {
        revision: number;
    }): Promise<IngressSettings>;
}
export declare class PortsResource {
    private readonly client;
    constructor(client: Client);
    list(id: string, signal?: AbortSignal): Promise<RawIngress[]>;
    publish(id: string, port: number, protocols?: RawProtocol[], options?: WriteOptions): Promise<Pick<RawIngress, "revision" | "mapping_id" | "guest_port" | "public_port" | "protocols">>;
    remove(id: string, port: number, options: WriteOptions & {
        revision: number;
    }): Promise<Pick<RawIngress, "revision" | "mapping_id" | "guest_port" | "public_port" | "protocols"> & {
        deleted: true;
    }>;
}
export declare class DomainsResource {
    private readonly client;
    constructor(client: Client);
    list(id: string, signal?: AbortSignal): Promise<MachineDomain[]>;
    plan(id: string, host: string, signal?: AbortSignal, proxySubdomains?: boolean): Promise<DomainPlan>;
    confirm(id: string, host: string, options?: WriteOptions & {
        proxySubdomains?: boolean;
    }): Promise<MachineDomain>;
    remove(id: string, host: string, options: WriteOptions & {
        revision: number;
    }): Promise<MachineDomain & {
        deleted: true;
    }>;
}
