import json
import unittest
from unittest.mock import patch

import httpx

from sandbox_platform import AsyncClient, Client, Mutation
from sandbox_platform.computer import AsyncComputerResource, ComputerResource
from sandbox_platform.computer_models import (
    from_claude_computer_call, from_openai_computer_call, to_claude_computer_result,
)

FENCE = {"binding_generation": 2, "execution_epoch": 4, "display_generation": 9}
IMAGE = {**FENCE, "format": "png", "data": "YQ==", "width": 100, "height": 50,
         "transform": {"x": 40, "y": 80, "width": 200, "height": 100, "source_width": 400, "source_height": 200}}


def step(action_id):
    return {"action": {"type": "click", "x": 10, "y": 12}, "options": {"intent": Mutation("epoch", action_id)}}


def handler(calls):
    def respond(request):
        calls.append((request.method, request.url.path))
        if request.method == "POST":
            action = json.loads(request.content)
            action_id = action["action_id"]
            if request.headers["Idempotency-Key"] != action_id or request.headers["If-Control-Epoch"] != "epoch":
                raise AssertionError("The request did not retain its original intent")
            if action_id == "unknown":
                raise httpx.ReadError("response lost", request=request)
            return httpx.Response(200, json={**FENCE, "action_id": action_id,
                                            "status": "failed" if action_id == "failed" else "completed"})
        if request.url.path != "/v1/machines/guest/computer/actions/unknown":
            raise AssertionError(f"Unexpected receipt route {request.url.path}")
        return httpx.Response(200, json={**FENCE, "action_id": "unknown", "status": "completed"})

    return respond


class ComputerTests(unittest.TestCase):
    def test_desktop_socket_uses_rfb_subprotocol(self):
        with Client("https://platform.invalid", "token") as client, patch.object(client, "tunnel") as tunnel:
            self.assertIs(client.desktop_socket("viewer", open_timeout=3), tunnel.return_value)
            tunnel.assert_called_once_with("desktop-sessions/viewer/tunnel", protocol="sandbox.rfb.v1", open_timeout=3)

    def test_input_failure_stops_following_actions(self):
        calls = []
        origin = "https://platform.invalid"
        with Client(origin, "token") as client:
            client._http.close()
            client._http = httpx.Client(base_url=origin + "/v1/", transport=httpx.MockTransport(handler(calls)))
            computer = ComputerResource(client)
            result = computer.sequence("guest", FENCE, [step("done"), step("failed"), step("skipped")])
            self.assertEqual([entry["status"] for entry in result], ["completed", "failed", "not_run"])
            self.assertEqual([method for method, _ in calls], ["POST", "POST"])

    def test_adapters_use_supplied_coordinate_space_and_surface_approval(self):
        call = {"type": "computer_call", "call_id": "original", "status": "completed",
                "actions": [{"type": "click", "x": 20, "y": 10, "keys": ["SHIFT"]}]}
        self.assertEqual(from_openai_computer_call(call, IMAGE)["steps"], [{
            "action": {"type": "click", "x": 81, "y": 101, "button": "left", "count": 1, "modifiers": ["Shift"]},
        }])
        pending = from_openai_computer_call({**call, "pending_safety_checks": [{"id": "check"}]}, IMAGE)
        self.assertEqual(pending, {"status": "approval_required", "call_id": "original",
                                   "pending_safety_checks": [{"id": "check"}]})
        claude = from_claude_computer_call({"type": "tool_use", "id": "tool", "name": "zoom", "toolset_name": "computer",
                                           "input": {"region": [0, 0, 20, 10]}}, IMAGE)
        self.assertEqual(claude["steps"][0]["capture"]["crop"], {"x": 40, "y": 80, "width": 40, "height": 20})
        self.assertEqual(to_claude_computer_result(claude, screenshot=IMAGE)["toolset_name"], "computer")


class AsyncComputerTests(unittest.IsolatedAsyncioTestCase):
    async def test_desktop_socket_uses_rfb_subprotocol(self):
        async with AsyncClient("https://platform.invalid", "token") as client:
            with patch.object(client, "tunnel") as tunnel:
                self.assertIs(await client.desktop_socket("viewer"), tunnel.return_value)
                tunnel.assert_awaited_once_with("desktop-sessions/viewer/tunnel", protocol="sandbox.rfb.v1")

    async def test_response_loss_retains_original_receipt(self):
        calls = []
        origin = "https://platform.invalid"
        async with AsyncClient(origin, "token") as client:
            await client._http.aclose()
            client._http = httpx.AsyncClient(base_url=origin + "/v1/", transport=httpx.MockTransport(handler(calls)))
            computer = AsyncComputerResource(client)
            result = await computer.sequence("guest", FENCE, [step("unknown"), step("skipped")])
            self.assertEqual([entry["status"] for entry in result], ["unknown", "not_run"])
            receipt = await computer.receipt("guest", result[0]["action_id"])
            self.assertEqual(receipt["status"], "completed")
            self.assertEqual([method for method, _ in calls], ["POST", "GET"])
