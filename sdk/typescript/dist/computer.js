import { machine } from "./index.js";
import { PlatformError, UnknownWriteError } from "./errors.js";
function computerPath(id) { return machine(id) + "/computer"; }
function viewerPath(id) { return "desktop-sessions/" + encodeURIComponent(id); }
function fenceFields({ binding_generation, execution_epoch, display_generation }) {
    return { binding_generation, execution_epoch, display_generation };
}
function sameExecution(a, b) {
    return a.binding_generation === b.binding_generation && a.execution_epoch === b.execution_epoch;
}
export function screenshotPoint(image, { x, y }) {
    if (!Number.isInteger(x) || !Number.isInteger(y) || x < 0 || y < 0 || x >= image.width || y >= image.height) {
        throw new RangeError("The coordinate is outside the screenshot.");
    }
    const origin = image.transform;
    return {
        x: origin.x + Math.floor((x + 0.5) * origin.width / image.width),
        y: origin.y + Math.floor((y + 0.5) * origin.height / image.height),
    };
}
/** Input requests run once. Use receipt() to observe an uncertain input by its original ID. */
export class ComputerResource {
    client;
    constructor(client) {
        this.client = client;
    }
    display(id, signal) {
        return this.client.get(computerPath(id) + "/display", signal);
    }
    screenshot(id, options = {}, signal) {
        return this.client.mutate(computerPath(id) + "/screenshot", options, { signal });
    }
    async apps(id, signal) {
        const response = await this.client.get(computerPath(id) + "/apps", signal);
        return response.items ?? [];
    }
    dropTarget(id, signal) {
        return this.client.get(computerPath(id) + "/drop-target", signal);
    }
    viewer(id, signal) {
        return this.client.get(viewerPath(id), signal);
    }
    renewViewer(id, options) {
        return this.client.mutate(viewerPath(id) + "/renew", {}, options);
    }
    resizeViewer(id, width, height, generation, signal) {
        return this.client.mutate(viewerPath(id) + "/display", { width, height, display_generation: generation }, { signal });
    }
    launchViewerApp(id, app, signal) {
        return this.client.mutate(viewerPath(id) + "/apps", { id: app }, { signal });
    }
    async action(id, fence, action, options = {}) {
        const { screenshot, delayMs, signal, revision } = options;
        const intent = options.intent ?? await this.client.intent(signal);
        const actionId = options.actionId ?? intent.key;
        const unknown = (message) => ({
            ...fenceFields(fence), action_id: actionId, status: "unknown", error: { code: "OUTCOME_UNKNOWN", message },
        });
        try {
            const response = await this.client.mutate(computerPath(id) + "/actions", {
                ...fenceFields(fence), action_id: actionId, action, screenshot, delay_ms: delayMs,
            }, { signal, revision, intent });
            if (response?.action_id !== actionId || !sameExecution(fence, response) ||
                !["sent", "completed", "failed", "unknown"].includes(response.status)) {
                return unknown("The server did not return a matching input receipt.");
            }
            return response;
        }
        catch (error) {
            if (error instanceof UnknownWriteError || error instanceof PlatformError && error.effect === "unknown") {
                return unknown(error.message);
            }
            throw error;
        }
    }
    receipt(id, actionId, signal) {
        return this.client.get(computerPath(id) + "/actions/" + encodeURIComponent(actionId), signal);
    }
    async sequence(id, initial, steps, signal) {
        const results = steps.map(() => ({ status: "not_run" }));
        let fence = initial;
        for (const [index, step] of steps.entries()) {
            try {
                signal?.throwIfAborted();
                if ("capture" in step) {
                    const screenshot = await this.screenshot(id, step.capture, signal);
                    if (!sameExecution(fence, screenshot) || fence.display_generation !== screenshot.display_generation) {
                        throw new Error("The display changed before the screenshot was captured.");
                    }
                    results[index] = { status: "completed", screenshot };
                    continue;
                }
                const receipt = await this.action(id, fence, step.action, { ...step.options, signal });
                const status = receipt.status === "sent" ? "unknown" : receipt.screenshot_error ? "failed" : receipt.status;
                results[index] = { status, receipt, actionId: receipt.action_id, screenshot: receipt.screenshot,
                    error: receipt.error ?? receipt.screenshot_error };
                if (status !== "completed")
                    break;
                if (receipt.display && sameExecution(fence, receipt.display))
                    fence = receipt.display;
            }
            catch (error) {
                results[index] = { status: "failed", error };
                break;
            }
        }
        return results;
    }
}
