const runtimeKey = Symbol.for("@sandbox-platform/automation.runtime");
function runtime() {
    const value = globalThis[runtimeKey];
    if (!value)
        throw new Error("Run this script with the Sandbox Platform automation runner");
    return value;
}
export class AutomationError extends Error {
    code;
    effect;
    executionId;
    constructor(failure, options) {
        super(failure.message, options);
        this.name = "AutomationError";
        this.code = failure.code;
        this.effect = failure.effect;
        this.executionId = failure.execution_id;
    }
}
export function platform() {
    const sdk = runtime().sdk;
    if (!sdk)
        throw new AutomationError({ code: "CAPABILITY_UNSUPPORTED", message: "Guest platform SDK is unavailable" });
    return sdk;
}
export function localDevice() {
    const device = runtime().device;
    if (!device)
        throw new AutomationError({ code: "CAPABILITY_UNSUPPORTED", message: "The source device file bridge is unavailable" });
    return device;
}
export const every = (spec, handler) => runtime().every(spec, handler);
export const object = (name) => runtime().object(name);
export const panic = (message) => runtime().panic(message);
export const defineTool = (slug, schemaHash) => ({ slug, schemaHash });
export const defineEvent = (slug, schemaHash, required) => ({ slug, schemaHash, required });
export function defineMachineToolkit(name, tools) {
    return buildToolkit(name, tools, {}, true);
}
export function defineToolkit(name, tools, events) {
    return buildToolkit(name, tools, events);
}
function buildToolkit(name, tools, events, machineScoped) {
    const bind = (alias) => {
        function address(definition) {
            return { toolkit: name, alias, slug: definition.slug, schema_hash: definition.schemaHash, machine_scoped: machineScoped };
        }
        async function tool(definition, args) {
            try {
                return await runtime().tool({ ...address(definition), args });
            }
            catch (cause) {
                if (cause instanceof AutomationError)
                    throw cause;
                const failure = cause;
                if (typeof failure?.code === "string" && typeof failure.message === "string") {
                    throw new AutomationError({ ...failure, code: failure.code, message: failure.message }, { cause });
                }
                throw cause;
            }
        }
        const methods = Object.fromEntries(Object.entries(tools).map(([key, definition]) => [key, (args) => tool(definition, args)]));
        return {
            ...methods,
            events,
            tool,
            on(definition, ...registration) {
                const [config, handler] = registration.length === 1 ? [{}, registration[0]] : registration;
                if (typeof handler !== "function" || (definition.required && registration.length === 1)) {
                    throw new TypeError("Expected trigger configuration and handler");
                }
                runtime().on({ ...address(definition), config }, handler);
            },
        };
    };
    return { ...bind(), scoped: bind };
}
export function toolkit(name) {
    return defineToolkit(name, {}, {});
}
