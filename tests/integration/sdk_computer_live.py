#!/usr/bin/env python3
"""Exercise public Computer Use on an isolated running computer-use-v1 machine."""

from base64 import b64decode
import os
import ssl

from sandbox_platform import Client
from sandbox_platform.computer import screenshot_point
from sandbox_platform.computer_models import (
    from_claude_computer_call, from_openai_computer_call, to_claude_computer_result, to_openai_computer_screenshot,
)


def exercise(client, machine, socket_options):
    viewer = client.create_desktop_session(machine, "", ttl_seconds=60)["desktop_session_id"]
    try:
        with client.desktop_socket(viewer, open_timeout=20, close_timeout=5, **socket_options) as socket:
            assert socket.subprotocol == "sandbox.rfb.v1", socket.subprotocol
            greeting = socket.recv(timeout=20)
            assert isinstance(greeting, bytes) and greeting.startswith(b"RFB "), greeting
    finally:
        assert client.close_desktop_session(viewer)["state"] == "released"

    computer = client.machines.computer
    display = computer.display(machine)
    shot = computer.screenshot(machine, {"format": "png", "scale": 0.25})
    assert shot["display_generation"] == display["display_generation"]
    point = {"x": shot["width"] // 2, "y": shot["height"] // 2}
    move = from_openai_computer_call({
        "type": "computer_call", "call_id": "move", "actions": [{"type": "move", **point}, {"type": "screenshot"}],
    }, shot, {"format": "png", "scale": 0.25})
    moved, captured = computer.sequence(machine, shot, move["steps"])
    assert moved["status"] == captured["status"] == "completed", (moved, captured)
    after = captured["screenshot"]
    pixels = after["data"]
    assert b64decode(pixels).startswith(b"\x89PNG\r\n\x1a\n")
    assert to_openai_computer_screenshot(move["call_id"], after)["output"]["image_url"] == f"data:image/png;base64,{pixels}"
    assert computer.receipt(machine, moved["action_id"])["status"] == "completed"
    cursor = computer.action(machine, after, {"type": "cursor"})
    assert cursor["cursor"] == screenshot_point(shot, point), cursor

    def claude(name):
        return from_claude_computer_call({"type": "tool_use", "toolset_name": "computer", "id": name,
                                         "name": name, "input": {}}, after)

    down = claude("left_mouse_down")
    up = claude("left_mouse_up")
    try:
        pressed, = computer.sequence(machine, after, down["steps"])
        assert pressed["status"] == "completed", pressed
    finally:
        released, = computer.sequence(machine, computer.display(machine), up["steps"])
        assert released["status"] == "completed", released
        assert computer.receipt(machine, released["action_id"])["status"] == "completed"
    screenshot = computer.screenshot(machine, {"format": "png", "scale": 0.25})
    assert to_claude_computer_result(up, screenshot=screenshot)["content"][0]["source"]["data"] == screenshot["data"]
    print("28 Python: RFB connected; PNG, cursor, input and release receipts checked")


if __name__ == "__main__":
    cafile = os.environ.get("SSL_CERT_FILE")
    context = ssl.create_default_context(cafile=cafile)
    origin = os.environ["SDK_TEST_ORIGIN"]
    options = {"ssl": context} if origin.startswith("https:") else {}
    with Client(origin, os.environ["SDK_TEST_TOKEN"], verify=context) as sdk:
        exercise(sdk, os.environ["SDK_TEST_DESKTOP_MACHINE"], options)
