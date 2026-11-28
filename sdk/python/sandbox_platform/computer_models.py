"""Translate OpenAI and Claude computer tool data without calling a model."""

from __future__ import annotations

from math import ceil, floor, isfinite
from typing import Literal, TypedDict

from .computer import ComputerPoint, ComputerScreenshot, ComputerScreenshotOptions, ComputerStep, screenshot_point


class ComputerSafetyCheck(TypedDict, total=False):
    id: str
    code: str
    message: str


class OpenAIComputerCall(TypedDict, total=False):
    call_id: str
    status: Literal["ready", "approval_required"]
    steps: list[ComputerStep]
    pending_safety_checks: list[ComputerSafetyCheck]


class ClaudeComputerCall(TypedDict, total=False):
    tool_use_id: str
    toolset_name: Literal["computer"]
    steps: list[ComputerStep]


_KEYS = {
    "CTRL": "Ctrl", "CONTROL": "Ctrl", "ALT": "Alt", "SHIFT": "Shift", "META": "Super", "SUPER": "Super",
    "CMD": "Super", "COMMAND": "Super", "WIN": "Super", "ENTER": "Return", "RETURN": "Return", "ESC": "Escape",
    "ESCAPE": "Escape", "SPACE": "space", "SPACEBAR": "space", "BACKSPACE": "BackSpace", "TAB": "Tab",
    "DELETE": "Delete", "INS": "Insert", "INSERT": "Insert", "HOME": "Home", "END": "End", "CAPSLOCK": "Caps_Lock",
    "PAGEUP": "Page_Up", "PAGEDOWN": "Page_Down", "ARROWUP": "Up", "ARROWDOWN": "Down", "ARROWLEFT": "Left",
    "ARROWRIGHT": "Right", "UP": "Up", "DOWN": "Down", "LEFT": "Left", "RIGHT": "Right", "+": "plus",
    "-": "minus", ",": "comma", ".": "period", "/": "slash",
}


def _object(value):
    if not isinstance(value, dict):
        raise TypeError("Expected a computer tool object.")
    return value


def _string(value):
    if not isinstance(value, str):
        raise TypeError("Expected computer tool text.")
    return value


def _integer(value):
    if type(value) is not int:
        raise TypeError("Expected an integer from the computer tool.")
    return value


def _coordinate(image, x, y):
    if image is None:
        raise TypeError("A screenshot is required to map computer tool coordinates.")
    return screenshot_point(image, {"x": _integer(x), "y": _integer(y)})


def _pair(image, value):
    if not isinstance(value, (list, tuple)) or len(value) != 2:
        raise TypeError("Expected a pair of screenshot coordinates.")
    return _coordinate(image, *value)


def _key(value):
    key = _string(value)
    if not key or "+" in key and key != "+":
        raise TypeError("Expected one computer tool key.")
    return _KEYS.get(key.upper(), key.lower() if len(key) == 1 else key)


def _modifiers(values):
    if values is None:
        return {}
    if not isinstance(values, list):
        raise TypeError("Expected a list of computer tool modifiers.")
    result = list(dict.fromkeys(map(_key, values)))
    if any(key not in ("Ctrl", "Alt", "Shift", "Super") for key in result):
        raise ValueError("Pointer actions support Ctrl, Alt, Shift and Super modifiers.")
    return {"modifiers": result} if result else {}


def _wheel_amount(value):
    if not 1 <= value <= 100:
        raise ValueError("A scroll action supports 1 to 100 wheel clicks.")
    return value


def _milliseconds(value):
    if type(value) not in (int, float) or not 0 <= value <= 10 or not isfinite(value):
        raise ValueError("A computer action supports durations from 0 through 10 seconds.")
    return floor(value * 1000 + 0.5)


def _step(kind, **fields):
    return {"action": {"type": kind, **fields}}


def _openai_action(value, image, capture):
    action = _object(value)
    kind = action.get("type")
    if kind == "screenshot":
        return [{"capture": capture}]
    if kind in ("click", "double_click"):
        button = action.get("button", "left")
        if button not in ("left", "middle", "right"):
            raise ValueError("Unsupported computer tool pointer button.")
        return [_step("click", **_coordinate(image, action.get("x"), action.get("y")),
                      button=button, count=2 if kind == "double_click" else 1, **_modifiers(action.get("keys")))]
    if kind == "move":
        return [_step("move", **_coordinate(image, action.get("x"), action.get("y")),
                      **_modifiers(action.get("keys")))]
    if kind == "drag":
        points = action.get("path")
        if not isinstance(points, list) or not 2 <= len(points) <= 128:
            raise ValueError("A drag requires between 2 and 128 screenshot coordinates.")
        path = [_coordinate(image, point.get("x"), point.get("y")) if isinstance(point, dict)
                else _pair(image, point) for point in points]
        return [_step("drag", **path[0], to_x=path[-1]["x"], to_y=path[-1]["y"],
                      path=path, **_modifiers(action.get("keys")))]
    if kind == "scroll":
        point = _coordinate(image, action.get("x"), action.get("y"))
        modifiers = _modifiers(action.get("keys"))
        axes = [
            (_integer(action.get("scroll_y")), "up", "down"),
            (_integer(action.get("scroll_x")), "left", "right"),
        ]
        return [_step("scroll", direction=negative if delta < 0 else positive,
                      amount=_wheel_amount(max(1, (abs(delta) + 50) // 100)), **point, **modifiers)
                for delta, negative, positive in axes if delta != 0]
    if kind == "keypress":
        keys = action.get("keys")
        if not isinstance(keys, list) or not keys:
            raise TypeError("A keypress requires at least one key.")
        return [_step("key", key="+".join(map(_key, keys)))]
    if kind == "type":
        return [_step("type", text=_string(action.get("text")))]
    if kind == "wait":
        return [_step("wait", duration_ms=1000)]
    raise ValueError("Unsupported OpenAI computer action.")


def from_openai_computer_call(value, image: ComputerScreenshot | None = None,
                              capture: ComputerScreenshotOptions | None = None) -> OpenAIComputerCall:
    """Accept the Responses actions array or the legacy action. Blocked calls contain no executable steps."""
    call = _object(value)
    if call.get("type") != "computer_call":
        raise TypeError("Expected an OpenAI computer_call.")
    call_id = _string(call.get("call_id"))
    checks = call.get("pending_safety_checks")
    if checks is not None:
        if not isinstance(checks, list):
            raise TypeError("Expected an array of pending safety checks.")
        if checks:
            pending = [{"id": _string(_object(check).get("id")),
                        **{key: check[key] for key in ("code", "message") if isinstance(check.get(key), str)}}
                       for check in checks]
            return {"call_id": call_id, "status": "approval_required", "pending_safety_checks": pending}
    if "status" in call and call["status"] != "completed":
        raise TypeError("Expected a completed OpenAI computer call.")
    actions = call.get("actions")
    if actions is None:
        actions = [call["action"]] if "action" in call else []
    if not isinstance(actions, list) or not actions:
        raise TypeError("An OpenAI computer call requires at least one action.")
    steps = [step for action in actions for step in _openai_action(action, image, capture or {})]
    return {"call_id": call_id, "status": "ready", "steps": steps}


def to_openai_computer_screenshot(call_id: str, image: ComputerScreenshot):
    return {
        "type": "computer_call_output", "call_id": call_id,
        "output": {"type": "computer_screenshot", "image_url": f"data:image/{image['format']};base64,{image['data']}",
                   "detail": "original"},
    }


def _crop(image, value):
    if image is None or not isinstance(value, (list, tuple)) or len(value) != 4:
        raise TypeError("A zoom requires a region on the screenshot.")
    left, top, right, bottom = map(_integer, value)
    if not (0 <= left < right <= image["width"] and 0 <= top < bottom <= image["height"]):
        raise ValueError("The zoom region is outside the screenshot.")
    origin = image["transform"]
    scale_x, scale_y = origin["width"] / image["width"], origin["height"] / image["height"]
    return {"x": origin["x"] + floor(left * scale_x), "y": origin["y"] + floor(top * scale_y),
            "width": ceil(right * scale_x) - floor(left * scale_x),
            "height": ceil(bottom * scale_y) - floor(top * scale_y)}


def _claude_action(name, action, image, capture):
    def pointer_modifiers():
        return _modifiers(_string(action["text"]).split("+") if "text" in action else None)

    if name == "screenshot":
        return [{"capture": capture}]
    if name == "zoom":
        format = {"format": capture["format"]} if "format" in capture else {}
        return [{"capture": {**format, "crop": _crop(image, action.get("region"))}}]
    if name in ("left_click", "middle_click", "right_click", "double_click", "triple_click"):
        return [_step("click", **_pair(image, action.get("coordinate")),
                      button={"middle_click": "middle", "right_click": "right"}.get(name, "left"),
                      count={"double_click": 2, "triple_click": 3}.get(name, 1), **pointer_modifiers())]
    if name == "left_click_drag":
        start, end = _pair(image, action.get("start_coordinate")), _pair(image, action.get("coordinate"))
        return [_step("drag", **start, to_x=end["x"], to_y=end["y"], **pointer_modifiers())]
    if name == "left_mouse_down":
        return [_step("down")]
    if name == "left_mouse_up":
        return [_step("up")]
    if name == "mouse_move":
        return [_step("move", **_pair(image, action.get("coordinate")))]
    if name == "cursor_position":
        return [_step("cursor")]
    if name == "scroll":
        direction = action.get("scroll_direction")
        if direction not in ("up", "down", "left", "right"):
            raise ValueError("Unsupported Claude scroll direction.")
        point = _pair(image, action["coordinate"]) if "coordinate" in action else {}
        return [_step("scroll", direction=direction, amount=_wheel_amount(_integer(action.get("scroll_amount"))),
                      **point, **pointer_modifiers())]
    if name == "type":
        return [_step("type", text=_string(action.get("text")))]
    if name == "key":
        repeat = _integer(action.get("repeat", 1))
        if not 1 <= repeat <= 100:
            raise ValueError("Claude key repeat must be between 1 and 100.")
        key = "+".join(map(_key, _string(action.get("text")).split("+")))
        return [_step("key", key=key) for _ in range(repeat)]
    if name == "hold_key":
        key = "+".join(map(_key, _string(action.get("text")).split("+")))
        return [_step("key", key=key, duration_ms=_milliseconds(action.get("duration")))]
    if name == "wait":
        return [_step("wait", duration_ms=_milliseconds(action.get("duration")))]
    raise ValueError("Unsupported Claude computer action.")


def from_claude_computer_call(value, image: ComputerScreenshot | None = None,
                              capture: ComputerScreenshotOptions | None = None) -> ClaudeComputerCall:
    """Accept a current computer member tool or a legacy single computer tool block."""
    block = _object(value)
    if block.get("type") != "tool_use":
        raise TypeError("Expected a Claude computer tool_use block.")
    tool_use_id = _string(block.get("id"))
    action = _object(block.get("input"))
    if block.get("toolset_name") == "computer":
        steps = _claude_action(_string(block.get("name")), action, image, capture or {})
        return {"tool_use_id": tool_use_id, "toolset_name": "computer", "steps": steps}
    if "toolset_name" not in block and block.get("name") == "computer":
        steps = _claude_action(_string(action.get("action")), action, image, capture or {})
        return {"tool_use_id": tool_use_id, "steps": steps}
    raise TypeError("Expected a Claude computer tool_use block.")


def to_claude_computer_result(call: ClaudeComputerCall, *, screenshot: ComputerScreenshot | None = None,
                              text: str | None = None, is_error=False):
    if (screenshot is None) == (text is None) or screenshot is not None and is_error:
        raise ValueError("Provide a screenshot or a text result.")
    result = {"type": "tool_result", "tool_use_id": call["tool_use_id"]}
    if "toolset_name" in call:
        result["toolset_name"] = call["toolset_name"]
    if screenshot is not None:
        result["content"] = [{"type": "image", "source": {"type": "base64",
                              "media_type": f"image/{screenshot['format']}", "data": screenshot["data"]}}]
    else:
        result["content"] = [{"type": "text", "text": text}]
    if is_error:
        result["is_error"] = True
    return result


def to_claude_cursor_position(image: ComputerScreenshot, cursor: ComputerPoint) -> str:
    origin = image["transform"]
    x = floor((cursor["x"] - origin["x"]) * image["width"] / origin["width"])
    y = floor((cursor["y"] - origin["y"]) * image["height"] / origin["height"])
    screenshot_point(image, {"x": x, "y": y})
    return f"X={x}, Y={y}"
