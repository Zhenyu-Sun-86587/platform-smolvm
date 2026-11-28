import { screenshotPoint } from "./computer.js";
const keys = {
    CTRL: "Ctrl", CONTROL: "Ctrl", ALT: "Alt", SHIFT: "Shift", META: "Super", SUPER: "Super",
    CMD: "Super", COMMAND: "Super", WIN: "Super", ENTER: "Return", RETURN: "Return", ESC: "Escape", ESCAPE: "Escape",
    SPACE: "space", SPACEBAR: "space", BACKSPACE: "BackSpace", TAB: "Tab", DELETE: "Delete", INS: "Insert",
    INSERT: "Insert", HOME: "Home", END: "End", CAPSLOCK: "Caps_Lock", PAGEUP: "Page_Up", PAGEDOWN: "Page_Down",
    ARROWUP: "Up", ARROWDOWN: "Down", ARROWLEFT: "Left", ARROWRIGHT: "Right", UP: "Up", DOWN: "Down",
    LEFT: "Left", RIGHT: "Right", "+": "plus", "-": "minus", ",": "comma", ".": "period", "/": "slash",
};
function object(value) {
    if (value === null || typeof value !== "object" || Array.isArray(value))
        throw new TypeError("Expected a computer tool object.");
    return value;
}
function string(value) {
    if (typeof value !== "string")
        throw new TypeError("Expected computer tool text.");
    return value;
}
function integer(value) {
    if (typeof value !== "number" || !Number.isSafeInteger(value))
        throw new TypeError("Expected an integer from the computer tool.");
    return value;
}
function coordinate(image, x, y) {
    if (!image)
        throw new TypeError("A screenshot is required to map computer tool coordinates.");
    return screenshotPoint(image, { x: integer(x), y: integer(y) });
}
function pair(image, value) {
    if (!Array.isArray(value) || value.length !== 2)
        throw new TypeError("Expected a pair of screenshot coordinates.");
    return coordinate(image, value[0], value[1]);
}
function normalizedKey(value) {
    const key = string(value);
    if (!key || key.includes("+") && key !== "+")
        throw new TypeError("Expected one computer tool key.");
    const name = key.toUpperCase();
    return Object.hasOwn(keys, name) ? keys[name] : key.length === 1 ? key.toLowerCase() : key;
}
function modifierKeys(value) {
    if (value === undefined)
        return [];
    if (!Array.isArray(value))
        throw new TypeError("Expected a list of computer tool modifiers.");
    const result = value.map(normalizedKey);
    if (result.some(key => !["Ctrl", "Alt", "Shift", "Super"].includes(key))) {
        throw new TypeError("Pointer actions support Ctrl, Alt, Shift and Super modifiers.");
    }
    return [...new Set(result)];
}
function modifiers(value) {
    const result = modifierKeys(value);
    return result.length ? { modifiers: result } : {};
}
function button(value) {
    if (value === undefined)
        return "left";
    if (value === "left" || value === "middle" || value === "right")
        return value;
    throw new TypeError("Unsupported computer tool pointer button.");
}
function wheelAmount(value) {
    if (value < 1 || value > 100)
        throw new RangeError("A scroll action supports 1 to 100 wheel clicks.");
    return value;
}
function milliseconds(value) {
    if (typeof value !== "number" || !Number.isFinite(value) || value < 0 || value > 10) {
        throw new RangeError("A computer action supports durations from 0 through 10 seconds.");
    }
    return Math.round(value * 1000);
}
function openAIAction(input, image, capture) {
    switch (input.type) {
        case "screenshot": return [{ capture }];
        case "click":
        case "double_click":
            return [{ action: { type: "click", ...coordinate(image, input.x, input.y), button: button(input.button),
                        count: input.type === "double_click" ? 2 : 1, ...modifiers(input.keys) } }];
        case "move":
            return [{ action: { type: "move", ...coordinate(image, input.x, input.y), ...modifiers(input.keys) } }];
        case "drag": {
            if (!Array.isArray(input.path) || input.path.length < 2 || input.path.length > 128) {
                throw new RangeError("A drag requires between 2 and 128 screenshot coordinates.");
            }
            const path = input.path.map(point => {
                if (Array.isArray(point))
                    return pair(image, point);
                const { x, y } = object(point);
                return coordinate(image, x, y);
            });
            const end = path.at(-1);
            return [{ action: { type: "drag", ...path[0], to_x: end.x, to_y: end.y, path, ...modifiers(input.keys) } }];
        }
        case "scroll": {
            const point = coordinate(image, input.x, input.y);
            const modifier = modifiers(input.keys);
            const vertical = integer(input.scroll_y), horizontal = integer(input.scroll_x);
            const axes = [[vertical, "up", "down"], [horizontal, "left", "right"]];
            return axes.flatMap(([delta, negative, positive]) => delta === 0 ? [] : [{
                    action: { type: "scroll", direction: delta < 0 ? negative : positive,
                        amount: wheelAmount(Math.max(1, Math.round(Math.abs(delta) / 100))), ...point, ...modifier },
                }]);
        }
        case "keypress": {
            if (!Array.isArray(input.keys) || !input.keys.length)
                throw new TypeError("A keypress requires at least one key.");
            return [{ action: { type: "key", key: input.keys.map(normalizedKey).join("+") } }];
        }
        case "type": return [{ action: { type: "type", text: string(input.text) } }];
        case "wait": return [{ action: { type: "wait", duration_ms: 1000 } }];
        default: throw new TypeError("Unsupported OpenAI computer action.");
    }
}
/** Accepts both the Responses actions array and the legacy single action. Blocked calls have no executable steps. */
export function fromOpenAIComputerCall(value, image, capture = {}) {
    const input = object(value);
    if (input.type !== "computer_call")
        throw new TypeError("Expected an OpenAI computer_call.");
    const callId = string(input.call_id);
    const checks = input.pending_safety_checks ?? [];
    if (!Array.isArray(checks))
        throw new TypeError("Expected an array of pending safety checks.");
    if (checks.length) {
        return { callId, status: "approval_required", pendingSafetyChecks: checks.map(check => {
                const { id, code, message } = object(check);
                return { id: string(id), ...(typeof code === "string" ? { code } : {}),
                    ...(typeof message === "string" ? { message } : {}) };
            }) };
    }
    if (input.status !== undefined && input.status !== "completed") {
        throw new TypeError("Expected a completed OpenAI computer call.");
    }
    const actions = input.actions ?? (input.action ? [input.action] : []);
    if (!Array.isArray(actions) || !actions.length)
        throw new TypeError("An OpenAI computer call requires at least one action.");
    return { callId, status: "ready", steps: actions.flatMap(action => openAIAction(object(action), image, capture)) };
}
export function toOpenAIComputerScreenshot(callId, image) {
    return { type: "computer_call_output", call_id: callId,
        output: { type: "computer_screenshot", image_url: `data:image/${image.format};base64,${image.data}`, detail: "original" } };
}
function crop(image, value) {
    if (!image || !Array.isArray(value) || value.length !== 4)
        throw new TypeError("A zoom requires a region on the screenshot.");
    const [left, top, right, bottom] = value.map(integer);
    if (left < 0 || top < 0 || right <= left || bottom <= top || right > image.width || bottom > image.height) {
        throw new RangeError("The zoom region is outside the screenshot.");
    }
    const origin = image.transform;
    const scaleX = origin.width / image.width, scaleY = origin.height / image.height;
    return { x: origin.x + Math.floor(left * scaleX), y: origin.y + Math.floor(top * scaleY),
        width: Math.ceil(right * scaleX) - Math.floor(left * scaleX),
        height: Math.ceil(bottom * scaleY) - Math.floor(top * scaleY) };
}
function claudeAction(name, input, image, capture) {
    const pointerModifiers = () => modifiers(input.text === undefined ? undefined : string(input.text).split("+"));
    switch (name) {
        case "screenshot": return [{ capture }];
        case "zoom": return [{ capture: { format: capture.format, crop: crop(image, input.region) } }];
        case "left_click":
        case "middle_click":
        case "right_click":
        case "double_click":
        case "triple_click":
            return [{ action: { type: "click", ...pair(image, input.coordinate),
                        button: name === "middle_click" ? "middle" : name === "right_click" ? "right" : "left",
                        count: name === "double_click" ? 2 : name === "triple_click" ? 3 : 1, ...pointerModifiers() } }];
        case "left_click_drag": {
            const start = pair(image, input.start_coordinate), end = pair(image, input.coordinate);
            return [{ action: { type: "drag", ...start, to_x: end.x, to_y: end.y, ...pointerModifiers() } }];
        }
        case "left_mouse_down": return [{ action: { type: "down" } }];
        case "left_mouse_up": return [{ action: { type: "up" } }];
        case "mouse_move": return [{ action: { type: "move", ...pair(image, input.coordinate) } }];
        case "cursor_position": return [{ action: { type: "cursor" } }];
        case "scroll": {
            const direction = input.scroll_direction;
            if (direction !== "up" && direction !== "down" && direction !== "left" && direction !== "right") {
                throw new TypeError("Unsupported Claude scroll direction.");
            }
            return [{ action: { type: "scroll", direction, amount: wheelAmount(integer(input.scroll_amount)),
                        ...(input.coordinate === undefined ? {} : pair(image, input.coordinate)), ...pointerModifiers() } }];
        }
        case "type": return [{ action: { type: "type", text: string(input.text) } }];
        case "key": {
            const repeat = integer(input.repeat ?? 1);
            if (repeat < 1 || repeat > 100)
                throw new RangeError("Claude key repeat must be between 1 and 100.");
            const key = string(input.text).split("+").map(normalizedKey).join("+");
            return Array.from({ length: repeat }, () => ({ action: { type: "key", key } }));
        }
        case "hold_key": return [{ action: { type: "key", key: string(input.text).split("+").map(normalizedKey).join("+"),
                    duration_ms: milliseconds(input.duration) } }];
        case "wait": return [{ action: { type: "wait", duration_ms: milliseconds(input.duration) } }];
        default: throw new TypeError("Unsupported Claude computer action.");
    }
}
export function fromClaudeComputerCall(value, image, capture = {}) {
    const block = object(value);
    if (block.type !== "tool_use")
        throw new TypeError("Expected a Claude computer tool_use block.");
    const toolUseId = string(block.id);
    const input = object(block.input);
    if (block.toolset_name === "computer") {
        return { toolUseId, toolsetName: "computer", steps: claudeAction(string(block.name), input, image, capture) };
    }
    if (block.toolset_name === undefined && block.name === "computer") {
        return { toolUseId, steps: claudeAction(string(input.action), input, image, capture) };
    }
    throw new TypeError("Expected a Claude computer tool_use block.");
}
export function toClaudeComputerResult(call, value) {
    return {
        type: "tool_result", tool_use_id: call.toolUseId,
        ...(call.toolsetName ? { toolset_name: call.toolsetName } : {}),
        ...("screenshot" in value ? { content: [{ type: "image",
                    source: { type: "base64", media_type: `image/${value.screenshot.format}`, data: value.screenshot.data } }] }
            : { content: [{ type: "text", text: value.text }], ...(value.isError ? { is_error: true } : {}) }),
    };
}
export function toClaudeCursorPosition(image, cursor) {
    const origin = image.transform;
    const x = Math.floor((cursor.x - origin.x) * image.width / origin.width);
    const y = Math.floor((cursor.y - origin.y) * image.height / origin.height);
    screenshotPoint(image, { x, y });
    return `X=${x}, Y=${y}`;
}
