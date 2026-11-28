import type { Client, DesktopSession, WriteOptions } from "./index.js";
import type { EnvironmentRevision } from "./environment.js";
export interface ComputerFence {
    binding_generation: number;
    execution_epoch: number;
    display_generation: number;
}
export interface ComputerDisplay extends ComputerFence {
    width: number;
    height: number;
    held: boolean;
}
export interface ComputerPoint {
    x: number;
    y: number;
}
export interface ComputerRect extends ComputerPoint {
    width: number;
    height: number;
}
export type ComputerButton = "left" | "middle" | "right";
export type ComputerDirection = "up" | "down" | "left" | "right";
export type ComputerAction = ({
    type: "click";
    button?: ComputerButton;
    count?: number;
    modifiers?: string[];
} & ComputerPoint) | ({
    type: "down" | "up";
    button?: ComputerButton;
} & Partial<ComputerPoint>) | ({
    type: "move";
    modifiers?: string[];
} & ComputerPoint) | ({
    type: "drag";
    button?: ComputerButton;
    to_x: number;
    to_y: number;
    path?: ComputerPoint[];
    modifiers?: string[];
} & ComputerPoint) | ({
    type: "scroll";
    direction: ComputerDirection;
    amount?: number;
    modifiers?: string[];
} & Partial<ComputerPoint>) | {
    type: "type";
    text: string;
} | {
    type: "key";
    key: string;
    duration_ms?: number;
} | {
    type: "wait";
    duration_ms: number;
} | {
    type: "cursor" | "release";
} | {
    type: "hold";
    width?: number;
    height?: number;
} | {
    type: "launch";
    id: string;
};
export interface ComputerScreenshotOptions {
    format?: "png" | "jpeg" | "webp";
    crop?: ComputerRect;
    scale?: number;
}
export interface ComputerScreenshot extends ComputerFence {
    data: string;
    format: "png" | "jpeg" | "webp";
    width: number;
    height: number;
    transform: ComputerRect & {
        source_width: number;
        source_height: number;
    };
}
export interface ComputerReceipt extends ComputerFence {
    action_id: string;
    environment_revision?: EnvironmentRevision;
    status: "sent" | "completed" | "failed" | "unknown";
    error?: {
        code: string;
        message: string;
    };
    screenshot?: ComputerScreenshot;
    screenshot_error?: {
        code: string;
        message: string;
    };
    cursor?: ComputerPoint;
    display?: ComputerDisplay;
}
export interface ComputerApp {
    id: string;
    name: string;
    icon?: string;
}
export interface ComputerDropTarget {
    directory?: string;
    directory_bytes?: string;
    home?: string;
}
export interface ComputerActionOptions extends Omit<WriteOptions, "method"> {
    actionId?: string;
    screenshot?: ComputerScreenshotOptions;
    delayMs?: number;
}
export type ComputerStep = {
    action: ComputerAction;
    options?: Omit<ComputerActionOptions, "signal">;
} | {
    capture: ComputerScreenshotOptions;
};
export type ComputerStepResult = {
    status: "completed" | "failed" | "unknown";
    actionId?: string;
    receipt?: ComputerReceipt;
    screenshot?: ComputerScreenshot;
    error?: unknown;
} | {
    status: "not_run";
};
export declare function screenshotPoint(image: ComputerScreenshot, { x, y }: ComputerPoint): ComputerPoint;
/** Input requests run once. Use receipt() to observe an uncertain input by its original ID. */
export declare class ComputerResource {
    private readonly client;
    constructor(client: Client);
    display(id: string, signal?: AbortSignal): Promise<ComputerDisplay>;
    screenshot(id: string, options?: ComputerScreenshotOptions, signal?: AbortSignal): Promise<ComputerScreenshot>;
    apps(id: string, signal?: AbortSignal): Promise<ComputerApp[]>;
    dropTarget(id: string, signal?: AbortSignal): Promise<ComputerDropTarget>;
    viewer(id: string, signal?: AbortSignal): Promise<DesktopSession>;
    renewViewer(id: string, options?: Omit<WriteOptions, "method">): Promise<DesktopSession>;
    resizeViewer(id: string, width: number, height: number, generation: number, signal?: AbortSignal): Promise<ComputerDisplay>;
    launchViewerApp(id: string, app: string, signal?: AbortSignal): Promise<{
        id: string;
        environment_revision?: EnvironmentRevision;
    }>;
    action(id: string, fence: ComputerFence, action: ComputerAction, options?: ComputerActionOptions): Promise<ComputerReceipt>;
    receipt(id: string, actionId: string, signal?: AbortSignal): Promise<ComputerReceipt>;
    sequence(id: string, initial: ComputerFence, steps: readonly ComputerStep[], signal?: AbortSignal): Promise<ComputerStepResult[]>;
}
