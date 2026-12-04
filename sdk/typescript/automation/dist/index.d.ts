import type { GuestClient } from "@sandbox-platform/client/node";
export type Handler<T> = (value: T) => void | Promise<void>;
export interface ScheduleEvent {
    scheduled_at: string;
}
export interface AutomationDeviceSelection {
    device?: string;
}
export interface AutomationFileSelection extends AutomationDeviceSelection {
    head?: number;
    tail?: number;
    range?: string;
}
export interface AutomationDevice {
    share(name: string, options?: AutomationFileSelection): Promise<Uint8Array>;
    clipboard(options?: AutomationDeviceSelection): Promise<Uint8Array>;
}
export interface ToolAddress {
    toolkit: string;
    alias?: string;
    slug: string;
    schema_hash: string;
    machine_scoped?: true;
}
export interface AutomationFailure {
    code: string;
    message: string;
    effect?: string;
    execution_id?: string;
}
export declare class AutomationError extends Error {
    readonly code: string;
    readonly effect?: string;
    readonly executionId?: string;
    constructor(failure: AutomationFailure, options?: ErrorOptions);
}
export declare function platform(): GuestClient;
export declare function localDevice(): AutomationDevice;
export declare const every: (spec: string, handler: Handler<ScheduleEvent>) => void;
export declare const object: <T extends object>(name: string) => T;
export declare const panic: (message: string) => never;
export interface Tool<Input extends object = object, Output = unknown> {
    readonly slug: string;
    readonly schemaHash: string;
    readonly types?: {
        input: Input;
        output: Output;
    };
}
export interface Event<Config = unknown, Payload = unknown, Required extends boolean = boolean> {
    readonly slug: string;
    readonly schemaHash: string;
    readonly required: Required;
    readonly types?: {
        config: Config;
        payload: Payload;
    };
}
export declare const defineTool: <Input extends object, Output>(slug: string, schemaHash: string) => Tool<Input, Output>;
export declare const defineEvent: <Config, Payload, Required extends boolean>(slug: string, schemaHash: string, required: Required) => Event<Config, Payload, Required>;
type Tools = Readonly<Record<string, Tool>>;
type Events = Readonly<Record<string, Event>>;
type Methods<T extends Tools> = {
    [K in keyof T]: T[K] extends Tool<infer Input, infer Output> ? (args: Input) => Promise<Output> : never;
};
type Registration<E extends Event> = E extends Event<infer Config, infer Payload, infer Required> ? Required extends true ? [config: Config, handler: Handler<Payload>] : [handler: Handler<Payload>] | [config: Config, handler: Handler<Payload>] : never;
export interface Toolkit<E extends Events> {
    readonly events: E;
    tool<Input extends object, Output>(tool: Tool<Input, Output>, args: Input): Promise<Output>;
    on<T extends E[keyof E]>(event: T, ...registration: Registration<T>): void;
}
export type DefinedToolkit<T extends Tools, E extends Events> = Toolkit<E> & Methods<T> & {
    scoped(alias: string): Toolkit<E> & Methods<T>;
};
export declare function defineMachineToolkit<T extends Tools>(name: string, tools: T): Methods<T>;
export declare function defineToolkit<T extends Tools, E extends Events>(name: string, tools: T, events: E): DefinedToolkit<T, E>;
export declare function toolkit(name: string): DefinedToolkit<Record<never, never>, Record<string, Event>>;
export {};
