import type { GuestClient } from "@sandbox-platform/client/node"

export type Handler<T> = (value: T) => void | Promise<void>
export interface ScheduleEvent { scheduled_at: string }

export interface AutomationDeviceSelection {
  device?: string
}

export interface AutomationFileSelection extends AutomationDeviceSelection {
  head?: number
  tail?: number
  range?: string
}

export interface AutomationDevice {
  share(name: string, options?: AutomationFileSelection): Promise<Uint8Array>
  clipboard(options?: AutomationDeviceSelection): Promise<Uint8Array>
}

export interface ToolAddress {
  toolkit: string
  alias?: string
  slug: string
  schema_hash: string
  machine_scoped?: true
}

interface Runtime {
  tool(input: ToolAddress & { args: object }): Promise<unknown>
  on<T>(input: ToolAddress & { config: unknown }, handler: Handler<T>): void
  every(spec: string, handler: Handler<ScheduleEvent>): void
  object<T extends object>(name: string): T
  panic(message: string): never
  sdk?: GuestClient
  device?: AutomationDevice
}

const runtimeKey = Symbol.for("@sandbox-platform/automation.runtime")

function runtime(): Runtime {
  const value = (globalThis as typeof globalThis & { [runtimeKey]?: Runtime })[runtimeKey]
  if (!value) throw new Error("Run this script with the Sandbox Platform automation runner")
  return value
}

export interface AutomationFailure {
  code: string
  message: string
  effect?: string
  execution_id?: string
}

export class AutomationError extends Error {
  readonly code: string
  readonly effect?: string
  readonly executionId?: string

  constructor(failure: AutomationFailure, options?: ErrorOptions) {
    super(failure.message, options)
    this.name = "AutomationError"
    this.code = failure.code
    this.effect = failure.effect
    this.executionId = failure.execution_id
  }
}

export function platform(): GuestClient {
  const sdk = runtime().sdk
  if (!sdk) throw new AutomationError({ code: "CAPABILITY_UNSUPPORTED", message: "Guest platform SDK is unavailable" })
  return sdk
}

export function localDevice(): AutomationDevice {
  const device = runtime().device
  if (!device) throw new AutomationError({ code: "CAPABILITY_UNSUPPORTED", message: "The source device file bridge is unavailable" })
  return device
}

export const every = (spec: string, handler: Handler<ScheduleEvent>) => runtime().every(spec, handler)
export const object = <T extends object>(name: string): T => runtime().object<T>(name)
export const panic = (message: string): never => runtime().panic(message)

export interface Tool<Input extends object = object, Output = unknown> {
  readonly slug: string
  readonly schemaHash: string
  readonly types?: { input: Input; output: Output }
}

export interface Event<Config = unknown, Payload = unknown, Required extends boolean = boolean> {
  readonly slug: string
  readonly schemaHash: string
  readonly required: Required
  readonly types?: { config: Config; payload: Payload }
}

export const defineTool = <Input extends object, Output>(slug: string, schemaHash: string): Tool<Input, Output> => ({ slug, schemaHash })
export const defineEvent = <Config, Payload, Required extends boolean>(
  slug: string, schemaHash: string, required: Required,
): Event<Config, Payload, Required> => ({ slug, schemaHash, required })

type Tools = Readonly<Record<string, Tool>>
type Events = Readonly<Record<string, Event>>

type Methods<T extends Tools> = {
  [K in keyof T]: T[K] extends Tool<infer Input, infer Output> ? (args: Input) => Promise<Output> : never
}

type Registration<E extends Event> =
  E extends Event<infer Config, infer Payload, infer Required>
    ? Required extends true ? [config: Config, handler: Handler<Payload>]
      : [handler: Handler<Payload>] | [config: Config, handler: Handler<Payload>]
    : never

export interface Toolkit<E extends Events> {
  readonly events: E
  tool<Input extends object, Output>(tool: Tool<Input, Output>, args: Input): Promise<Output>
  on<T extends E[keyof E]>(event: T, ...registration: Registration<T>): void
}

export type DefinedToolkit<T extends Tools, E extends Events> = Toolkit<E> & Methods<T> & {
  scoped(alias: string): Toolkit<E> & Methods<T>
}

export function defineMachineToolkit<T extends Tools>(name: string, tools: T): Methods<T> {
  return buildToolkit(name, tools, {}, true)
}

export function defineToolkit<T extends Tools, E extends Events>(name: string, tools: T, events: E): DefinedToolkit<T, E> {
  return buildToolkit(name, tools, events)
}

function buildToolkit<T extends Tools, E extends Events>(name: string, tools: T, events: E, machineScoped?: true): DefinedToolkit<T, E> {
  const bind = (alias?: string): Toolkit<E> & Methods<T> => {
    function address(definition: Tool | Event): ToolAddress {
      return { toolkit: name, alias, slug: definition.slug, schema_hash: definition.schemaHash, machine_scoped: machineScoped }
    }
    async function tool<Input extends object, Output>(definition: Tool<Input, Output>, args: Input): Promise<Output> {
      try {
        return await runtime().tool({ ...address(definition), args }) as Output
      } catch (cause) {
        if (cause instanceof AutomationError) throw cause
        const failure = cause as Partial<AutomationFailure> | undefined
        if (typeof failure?.code === "string" && typeof failure.message === "string") {
          throw new AutomationError({ ...failure, code: failure.code, message: failure.message }, { cause })
        }
        throw cause
      }
    }
    const methods = Object.fromEntries(Object.entries(tools).map(([key, definition]) => [key, (args: object) => tool(definition, args)]))
    return {
      ...methods,
      events,
      tool,
      on<T extends E[keyof E]>(definition: T, ...registration: Registration<T>) {
        const [config, handler] = registration.length === 1 ? [{}, registration[0]] : registration
        if (typeof handler !== "function" || (definition.required && registration.length === 1)) {
          throw new TypeError("Expected trigger configuration and handler")
        }
        runtime().on({ ...address(definition), config }, handler as Handler<unknown>)
      },
    } as Toolkit<E> & Methods<T>
  }
  return { ...bind(), scoped: bind }
}

export function toolkit(name: string): DefinedToolkit<Record<never, never>, Record<string, Event>> {
  return defineToolkit(name, {}, {})
}
