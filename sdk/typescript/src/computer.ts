import { machine } from "./index.js"
import type { Client, DesktopSession, WriteOptions } from "./index.js"
import type { EnvironmentRevision } from "./environment.js"
import { PlatformError, UnknownWriteError } from "./errors.js"

export interface ComputerFence {
  binding_generation: number
  execution_epoch: number
  display_generation: number
}

export interface ComputerDisplay extends ComputerFence {
  width: number
  height: number
  held: boolean
}

export interface ComputerPoint { x: number; y: number }
export interface ComputerRect extends ComputerPoint { width: number; height: number }
export type ComputerButton = "left" | "middle" | "right"
export type ComputerDirection = "up" | "down" | "left" | "right"

export type ComputerAction =
  | ({ type: "click"; button?: ComputerButton; count?: number; modifiers?: string[] } & ComputerPoint)
  | ({ type: "down" | "up"; button?: ComputerButton } & Partial<ComputerPoint>)
  | ({ type: "move"; modifiers?: string[] } & ComputerPoint)
  | ({ type: "drag"; button?: ComputerButton; to_x: number; to_y: number; path?: ComputerPoint[]; modifiers?: string[] } & ComputerPoint)
  | ({ type: "scroll"; direction: ComputerDirection; amount?: number; modifiers?: string[] } & Partial<ComputerPoint>)
  | { type: "type"; text: string }
  | { type: "key"; key: string; duration_ms?: number }
  | { type: "wait"; duration_ms: number }
  | { type: "cursor" | "release" }
  | { type: "hold"; width?: number; height?: number }
  | { type: "launch"; id: string }

export interface ComputerScreenshotOptions {
  format?: "png" | "jpeg" | "webp"
  crop?: ComputerRect
  scale?: number
}

export interface ComputerScreenshot extends ComputerFence {
  data: string
  format: "png" | "jpeg" | "webp"
  width: number
  height: number
  transform: ComputerRect & { source_width: number; source_height: number }
}

export interface ComputerReceipt extends ComputerFence {
  action_id: string
  environment_revision?: EnvironmentRevision
  status: "sent" | "completed" | "failed" | "unknown"
  error?: { code: string; message: string }
  screenshot?: ComputerScreenshot
  screenshot_error?: { code: string; message: string }
  cursor?: ComputerPoint
  display?: ComputerDisplay
}

export interface ComputerApp { id: string; name: string; icon?: string }
export interface ComputerDropTarget { directory?: string; directory_bytes?: string; home?: string }
export interface ComputerActionOptions extends Omit<WriteOptions, "method"> {
  actionId?: string
  screenshot?: ComputerScreenshotOptions
  delayMs?: number
}

export type ComputerStep = { action: ComputerAction; options?: Omit<ComputerActionOptions, "signal"> }
  | { capture: ComputerScreenshotOptions }
export type ComputerStepResult =
  | { status: "completed" | "failed" | "unknown"; actionId?: string; receipt?: ComputerReceipt;
      screenshot?: ComputerScreenshot; error?: unknown }
  | { status: "not_run" }

function computerPath(id: string) { return machine(id) + "/computer" }
function viewerPath(id: string) { return "desktop-sessions/" + encodeURIComponent(id) }

function fenceFields({ binding_generation, execution_epoch, display_generation }: ComputerFence): ComputerFence {
  return { binding_generation, execution_epoch, display_generation }
}

function sameExecution(a: ComputerFence, b: ComputerFence) {
  return a.binding_generation === b.binding_generation && a.execution_epoch === b.execution_epoch
}

export function screenshotPoint(image: ComputerScreenshot, { x, y }: ComputerPoint): ComputerPoint {
  if (!Number.isInteger(x) || !Number.isInteger(y) || x < 0 || y < 0 || x >= image.width || y >= image.height) {
    throw new RangeError("The coordinate is outside the screenshot.")
  }
  const origin = image.transform
  return {
    x: origin.x + Math.floor((x + 0.5) * origin.width / image.width),
    y: origin.y + Math.floor((y + 0.5) * origin.height / image.height),
  }
}

/** Input requests run once. Use receipt() to observe an uncertain input by its original ID. */
export class ComputerResource {
  constructor(private readonly client: Client) {}

  display(id: string, signal?: AbortSignal) {
    return this.client.get<ComputerDisplay>(computerPath(id) + "/display", signal)
  }

  screenshot(id: string, options: ComputerScreenshotOptions = {}, signal?: AbortSignal) {
    return this.client.mutate<ComputerScreenshot>(computerPath(id) + "/screenshot", options, { signal })
  }

  async apps(id: string, signal?: AbortSignal) {
    const response = await this.client.get<{ items: ComputerApp[] }>(computerPath(id) + "/apps", signal)
    return response.items ?? []
  }

  dropTarget(id: string, signal?: AbortSignal) {
    return this.client.get<ComputerDropTarget>(computerPath(id) + "/drop-target", signal)
  }

  viewer(id: string, signal?: AbortSignal) {
    return this.client.get<DesktopSession>(viewerPath(id), signal)
  }

  renewViewer(id: string, options?: Omit<WriteOptions, "method">) {
    return this.client.mutate<DesktopSession>(viewerPath(id) + "/renew", {}, options)
  }

  resizeViewer(id: string, width: number, height: number, generation: number, signal?: AbortSignal) {
    return this.client.mutate<ComputerDisplay>(viewerPath(id) + "/display",
      { width, height, display_generation: generation }, { signal })
  }

  launchViewerApp(id: string, app: string, signal?: AbortSignal) {
    return this.client.mutate<{ id: string; environment_revision?: EnvironmentRevision }>(viewerPath(id) + "/apps", { id: app }, { signal })
  }

  async action(id: string, fence: ComputerFence, action: ComputerAction, options: ComputerActionOptions = {}): Promise<ComputerReceipt> {
    const { screenshot, delayMs, signal, revision } = options
    const intent = options.intent ?? await this.client.intent(signal)
    const actionId = options.actionId ?? intent.key
    const unknown = (message: string): ComputerReceipt => ({
      ...fenceFields(fence), action_id: actionId, status: "unknown", error: { code: "OUTCOME_UNKNOWN", message },
    })
    try {
      const response = await this.client.mutate<ComputerReceipt>(computerPath(id) + "/actions", {
        ...fenceFields(fence), action_id: actionId, action, screenshot, delay_ms: delayMs,
      }, { signal, revision, intent })
      if (response?.action_id !== actionId || !sameExecution(fence, response) ||
          !["sent", "completed", "failed", "unknown"].includes(response.status)) {
        return unknown("The server did not return a matching input receipt.")
      }
      return response
    } catch (error) {
      if (error instanceof UnknownWriteError || error instanceof PlatformError && error.effect === "unknown") {
        return unknown(error.message)
      }
      throw error
    }
  }

  receipt(id: string, actionId: string, signal?: AbortSignal) {
    return this.client.get<ComputerReceipt>(computerPath(id) + "/actions/" + encodeURIComponent(actionId), signal)
  }

  async sequence(id: string, initial: ComputerFence, steps: readonly ComputerStep[],
    signal?: AbortSignal): Promise<ComputerStepResult[]> {
    const results: ComputerStepResult[] = steps.map(() => ({ status: "not_run" }))
    let fence = initial
    for (const [index, step] of steps.entries()) {
      try {
        signal?.throwIfAborted()
        if ("capture" in step) {
          const screenshot = await this.screenshot(id, step.capture, signal)
          if (!sameExecution(fence, screenshot) || fence.display_generation !== screenshot.display_generation) {
            throw new Error("The display changed before the screenshot was captured.")
          }
          results[index] = { status: "completed", screenshot }
          continue
        }
        const receipt = await this.action(id, fence, step.action, { ...step.options, signal })
        const status = receipt.status === "sent" ? "unknown" : receipt.screenshot_error ? "failed" : receipt.status
        results[index] = { status, receipt, actionId: receipt.action_id, screenshot: receipt.screenshot,
          error: receipt.error ?? receipt.screenshot_error }
        if (status !== "completed") break
        if (receipt.display && sameExecution(fence, receipt.display)) fence = receipt.display
      } catch (error) {
        results[index] = { status: "failed", error }
        break
      }
    }
    return results
  }
}
