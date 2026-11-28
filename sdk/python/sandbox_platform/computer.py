"""Desktop actions, display coordinates, and original action receipts."""

from __future__ import annotations

from json import JSONDecodeError
from math import floor
from typing import Literal, TypedDict

from .environment import EnvironmentRevision
from ._wire import Mutation, item
from .errors import PlatformError, UnknownOutcomeError


class ComputerFence(TypedDict):
    binding_generation: int
    execution_epoch: int
    display_generation: int


class ComputerPoint(TypedDict):
    x: int
    y: int


class ComputerRect(ComputerPoint):
    width: int
    height: int


class ComputerDisplay(ComputerFence):
    width: int
    height: int
    held: bool


class ComputerTransform(ComputerRect):
    source_width: int
    source_height: int


ImageFormat = Literal["png", "jpeg", "webp"]


class ComputerScreenshotOptions(TypedDict, total=False):
    format: ImageFormat
    crop: ComputerRect
    scale: float


class ComputerScreenshot(ComputerFence):
    data: str
    format: ImageFormat
    width: int
    height: int
    transform: ComputerTransform


class ComputerAction(TypedDict, total=False):
    type: Literal["click", "move", "down", "up", "drag", "scroll", "type", "key", "wait", "cursor", "hold", "release", "launch"]
    id: str
    x: int
    y: int
    to_x: int
    to_y: int
    button: Literal["left", "middle", "right"]
    count: int
    path: list[ComputerPoint]
    modifiers: list[str]
    direction: Literal["up", "down", "left", "right"]
    amount: int
    text: str
    key: str
    duration_ms: int
    width: int
    height: int


class ComputerError(TypedDict):
    code: str
    message: str


class ComputerReceipt(ComputerFence, total=False):
    action_id: str
    environment_revision: EnvironmentRevision
    status: Literal["sent", "completed", "failed", "unknown"]
    error: ComputerError
    screenshot: ComputerScreenshot
    screenshot_error: ComputerError
    cursor: ComputerPoint
    display: ComputerDisplay


class ComputerApp(TypedDict, total=False):
    id: str
    name: str
    icon: str


class ComputerDropTarget(TypedDict, total=False):
    directory: str
    directory_bytes: str
    home: str


class ComputerActionOptions(TypedDict, total=False):
    action_id: str
    intent: Mutation
    delay_ms: int
    screenshot: ComputerScreenshotOptions
    revision: int


class ComputerStep(TypedDict, total=False):
    action: ComputerAction
    options: ComputerActionOptions
    capture: ComputerScreenshotOptions


class ComputerStepResult(TypedDict, total=False):
    status: Literal["completed", "failed", "unknown", "not_run"]
    action_id: str
    receipt: ComputerReceipt
    screenshot: ComputerScreenshot
    error: Exception | ComputerError


def screenshot_point(image: ComputerScreenshot, point: ComputerPoint) -> ComputerPoint:
    """Map the center of a pixel in a screenshot to the original display."""
    x, y = point["x"], point["y"]
    if type(x) is not int or type(y) is not int or not (0 <= x < image["width"] and 0 <= y < image["height"]):
        raise ValueError("The coordinate is outside the screenshot.")
    origin = image["transform"]
    return {
        "x": origin["x"] + floor((x + 0.5) * origin["width"] / image["width"]),
        "y": origin["y"] + floor((y + 0.5) * origin["height"] / image["height"]),
    }


def _base(machine_id):
    return item("machines", machine_id) + "/computer"


def _receipt_path(machine_id, action_id):
    return item(_base(machine_id) + "/actions", action_id)


def _fence(fence):
    return {key: fence[key] for key in ("binding_generation", "execution_epoch", "display_generation")}


def _same_execution(a, b):
    return all(a[key] == b.get(key) for key in ("binding_generation", "execution_epoch"))


def _unknown(action_id, fence, error):
    return {
        **_fence(fence), "action_id": action_id, "status": "unknown",
        "error": {"code": "OUTCOME_UNKNOWN", "message": str(error)},
    }


def _check_receipt(action_id, fence, receipt):
    if (not isinstance(receipt, dict) or receipt.get("action_id") != action_id
            or not _same_execution(fence, receipt) or receipt.get("status") not in
            ("sent", "completed", "failed", "unknown")):
        return _unknown(action_id, fence, "The server did not return a matching input receipt.")
    return receipt


def _action_body(action_id, fence, action, screenshot, delay_ms):
    body = {**_fence(fence), "action_id": action_id, "action": action}
    if screenshot is not None:
        body["screenshot"] = screenshot
    if delay_ms is not None:
        body["delay_ms"] = delay_ms
    return body


def _capture_result(fence, screenshot):
    if not _same_execution(fence, screenshot) or fence["display_generation"] != screenshot["display_generation"]:
        raise ValueError("The display changed before the screenshot was captured.")
    return {"status": "completed", "screenshot": screenshot}


def _action_result(receipt):
    status = "unknown" if receipt["status"] == "sent" else (
        "failed" if "screenshot_error" in receipt else receipt["status"]
    )
    result = {"status": status, "receipt": receipt, "action_id": receipt["action_id"]}
    if "screenshot" in receipt:
        result["screenshot"] = receipt["screenshot"]
    if error := receipt.get("error") or receipt.get("screenshot_error"):
        result["error"] = error
    return result


class ComputerResource:
    """Input runs once. Query receipt() with the original action ID after an uncertain result."""

    def __init__(self, client):
        self._client = client

    def display(self, machine_id: str) -> ComputerDisplay:
        return self._client.get(_base(machine_id) + "/display")

    def screenshot(self, machine_id: str, options: ComputerScreenshotOptions | None = None) -> ComputerScreenshot:
        return self._client.mutate(_base(machine_id) + "/screenshot", options or {})

    def apps(self, machine_id: str) -> list[ComputerApp]:
        return self._client.get(_base(machine_id) + "/apps")["items"] or []

    def drop_target(self, machine_id: str) -> ComputerDropTarget:
        return self._client.get(_base(machine_id) + "/drop-target")

    def receipt(self, machine_id: str, action_id: str) -> ComputerReceipt:
        return self._client.get(_receipt_path(machine_id, action_id))

    def action(self, machine_id: str, fence: ComputerFence, action: ComputerAction, *, action_id=None,
               intent=None, delay_ms=None, screenshot=None, revision=None) -> ComputerReceipt:
        intent = intent or self._client.intent()
        action_id = intent.key if action_id is None else action_id
        body = _action_body(action_id, fence, action, screenshot, delay_ms)
        try:
            receipt = self._client.mutate(_base(machine_id) + "/actions", body, intent=intent, revision=revision)
        except (UnknownOutcomeError, JSONDecodeError) as error:
            return _unknown(action_id, fence, error)
        except PlatformError as error:
            if error.effect == "unknown" or error.code == "OUTCOME_UNKNOWN" or not error.code and error.status >= 500:
                return _unknown(action_id, fence, error)
            raise
        return _check_receipt(action_id, fence, receipt)

    def click(self, machine_id, fence: ComputerFence, x, y, *, button="left", count=1, **options) -> ComputerReceipt:
        action: ComputerAction = {"type": "click", "x": x, "y": y, "button": button, "count": count}
        return self.action(machine_id, fence, action, **options)

    def key(self, machine_id, fence: ComputerFence, key, *, modifiers=(), **options) -> ComputerReceipt:
        action: ComputerAction = {"type": "key", "key": key, "modifiers": list(modifiers)}
        return self.action(machine_id, fence, action, **options)

    def resize(self, session_id, width, height, *, display_generation, intent=None) -> ComputerDisplay:
        """Resize an existing managed Desktop Session at the observed display generation."""
        return self._client.desktop.resize(
            session_id, width, height, display_generation=display_generation, intent=intent,
        )

    def sequence(self, machine_id: str, fence: ComputerFence, steps: list[ComputerStep]) -> list[ComputerStepResult]:
        results = [{"status": "not_run"} for _ in steps]
        for index, step in enumerate(steps):
            try:
                if "capture" in step:
                    results[index] = _capture_result(fence, self.screenshot(machine_id, step["capture"]))
                    continue
                receipt = self.action(machine_id, fence, step["action"], **step.get("options", {}))
                results[index] = _action_result(receipt)
                if results[index]["status"] != "completed":
                    break
                if (display := receipt.get("display")) and _same_execution(fence, display):
                    fence = display
            except Exception as error:
                results[index] = {"status": "failed", "error": error}
                break
        return results


class AsyncComputerResource:
    """Async transport for the same single-action and original receipt API."""

    def __init__(self, client):
        self._client = client

    async def display(self, machine_id: str) -> ComputerDisplay:
        return await self._client.get(_base(machine_id) + "/display")

    async def screenshot(self, machine_id: str, options: ComputerScreenshotOptions | None = None) -> ComputerScreenshot:
        return await self._client.mutate(_base(machine_id) + "/screenshot", options or {})

    async def apps(self, machine_id: str) -> list[ComputerApp]:
        response = await self._client.get(_base(machine_id) + "/apps")
        return response["items"] or []

    async def drop_target(self, machine_id: str) -> ComputerDropTarget:
        return await self._client.get(_base(machine_id) + "/drop-target")

    async def receipt(self, machine_id: str, action_id: str) -> ComputerReceipt:
        return await self._client.get(_receipt_path(machine_id, action_id))

    async def action(self, machine_id: str, fence: ComputerFence, action: ComputerAction, *, action_id=None,
                     intent=None, delay_ms=None, screenshot=None, revision=None) -> ComputerReceipt:
        intent = intent or await self._client.intent()
        action_id = intent.key if action_id is None else action_id
        body = _action_body(action_id, fence, action, screenshot, delay_ms)
        try:
            receipt = await self._client.mutate(_base(machine_id) + "/actions", body, intent=intent, revision=revision)
        except (UnknownOutcomeError, JSONDecodeError) as error:
            return _unknown(action_id, fence, error)
        except PlatformError as error:
            if error.effect == "unknown" or error.code == "OUTCOME_UNKNOWN" or not error.code and error.status >= 500:
                return _unknown(action_id, fence, error)
            raise
        return _check_receipt(action_id, fence, receipt)

    async def click(self, machine_id, fence: ComputerFence, x, y, *, button="left", count=1, **options) -> ComputerReceipt:
        action: ComputerAction = {"type": "click", "x": x, "y": y, "button": button, "count": count}
        return await self.action(machine_id, fence, action, **options)

    async def key(self, machine_id, fence: ComputerFence, key, *, modifiers=(), **options) -> ComputerReceipt:
        action: ComputerAction = {"type": "key", "key": key, "modifiers": list(modifiers)}
        return await self.action(machine_id, fence, action, **options)

    async def resize(self, session_id, width, height, *, display_generation, intent=None) -> ComputerDisplay:
        """Resize an existing managed Desktop Session at the observed display generation."""
        return await self._client.desktop.resize(
            session_id, width, height, display_generation=display_generation, intent=intent,
        )

    async def sequence(self, machine_id: str, fence: ComputerFence, steps: list[ComputerStep]) -> list[ComputerStepResult]:
        results = [{"status": "not_run"} for _ in steps]
        for index, step in enumerate(steps):
            try:
                if "capture" in step:
                    results[index] = _capture_result(fence, await self.screenshot(machine_id, step["capture"]))
                    continue
                receipt = await self.action(machine_id, fence, step["action"], **step.get("options", {}))
                results[index] = _action_result(receipt)
                if results[index]["status"] != "completed":
                    break
                if (display := receipt.get("display")) and _same_execution(fence, display):
                    fence = display
            except Exception as error:
                results[index] = {"status": "failed", "error": error}
                break
        return results
