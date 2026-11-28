import type { ComputerPoint, ComputerScreenshot, ComputerScreenshotOptions, ComputerStep } from "./computer.js";
export interface ComputerSafetyCheck {
    id: string;
    code?: string;
    message?: string;
}
export type OpenAIComputerCall = {
    callId: string;
} & ({
    status: "ready";
    steps: ComputerStep[];
} | {
    status: "approval_required";
    pendingSafetyChecks: ComputerSafetyCheck[];
});
export interface ClaudeComputerCall {
    toolUseId: string;
    toolsetName?: "computer";
    steps: ComputerStep[];
}
/** Accepts both the Responses actions array and the legacy single action. Blocked calls have no executable steps. */
export declare function fromOpenAIComputerCall(value: unknown, image?: ComputerScreenshot, capture?: ComputerScreenshotOptions): OpenAIComputerCall;
export declare function toOpenAIComputerScreenshot(callId: string, image: ComputerScreenshot): {
    type: "computer_call_output";
    call_id: string;
    output: {
        type: "computer_screenshot";
        image_url: string;
        detail: "original";
    };
};
export declare function fromClaudeComputerCall(value: unknown, image?: ComputerScreenshot, capture?: ComputerScreenshotOptions): ClaudeComputerCall;
export declare function toClaudeComputerResult(call: Pick<ClaudeComputerCall, "toolUseId" | "toolsetName">, value: {
    screenshot: ComputerScreenshot;
} | {
    text: string;
    isError?: boolean;
}): {
    content: {
        type: "image";
        source: {
            type: "base64";
            media_type: string;
            data: string;
        };
    }[];
    toolset_name?: "computer" | undefined;
    type: "tool_result";
    tool_use_id: string;
} | {
    is_error?: boolean | undefined;
    content: {
        type: "text";
        text: string;
    }[];
    toolset_name?: "computer" | undefined;
    type: "tool_result";
    tool_use_id: string;
};
export declare function toClaudeCursorPosition(image: ComputerScreenshot, cursor: ComputerPoint): string;
