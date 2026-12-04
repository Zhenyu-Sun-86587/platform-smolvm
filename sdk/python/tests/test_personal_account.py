import asyncio
from datetime import datetime, timedelta, timezone
import json
import unittest

import httpx

from sandbox_platform import (
    AsyncClient, AsyncGuestClient, Client, GuestClient, GuestSelfDeleteIntent, GuestSelfDeleteUnknownError, Mutation,
)
from sandbox_platform._wire import http_options


MACHINE = "m_guest"
MUTATION = Mutation("original-epoch", "original-key")
RECEIPT = GuestSelfDeleteIntent(MACHINE, MUTATION.epoch, MUTATION.key)
OPERATION = {"operation_id": "op_original", "machine_id": MACHINE, "kind": "delete", "state": "queued"}
TERMINAL = {**OPERATION, "state": "succeeded", "effect": "applied"}
TOKEN = "sbg_" + "A" * 43
LOCATION = "/v1/operations/" + OPERATION["operation_id"]
ACCOUNT = {"principal_id": "p_current", "username": "owner", "device_id": "dev_current", "can_link_ssh_key": True}
CONFIG = {"default_template_id": None, "default_zone": None, "requires_template": True}
SSH_KEY = {"id": "key_device", "public_key": "ssh-key", "device_id": ACCOUNT["device_id"], "revision": 1}


class SelfDeleteAndAccountContract(unittest.TestCase):
    def guest_wire(self, outcome):
        writes = []

        def handle(request):
            if request.url.path == "/v1/guest/identity":
                self.assertNotIn("Authorization", request.headers)
                return httpx.Response(200, json={"machine_id": MACHINE})
            if request.url.path == "/v1/guest/credential":
                self.assertNotIn("Authorization", request.headers)
                self.assertEqual(json.loads(request.content), {"action": "machine.delete", "target_machine_id": MACHINE})
                expiry = (datetime.now(timezone.utc) + timedelta(minutes=1)).isoformat()
                return httpx.Response(200, json={"token": TOKEN, "expires_at": expiry})
            self.assertEqual(request.url.path, "/v1/guest/self-delete")
            writes.append(request)
            self.assertEqual(request.method, "POST")
            self.assertEqual(request.headers["Authorization"], f"Bearer {TOKEN}")
            self.assertNotIn("X-Guest-Target-Machine", request.headers)
            self.assertEqual(request.headers["If-Control-Epoch"], RECEIPT.control_epoch)
            self.assertEqual(request.headers["Idempotency-Key"], RECEIPT.idempotency_key)
            self.assertEqual(json.loads(request.content), {"confirm": "current"})
            if outcome == "disconnected":
                raise httpx.RemoteProtocolError("Guest disconnected", request=request)
            if outcome == "unknown-effect":
                return httpx.Response(409, json={"error": {"effect": "unknown", "code": "OUTCOME_UNKNOWN",
                                                            "operation_id": OPERATION["operation_id"]}})
            if outcome == "truncated-body":
                return httpx.Response(202, content=b"{", headers={"Location": LOCATION})
            return httpx.Response(202, json=OPERATION, headers={"Location": LOCATION})

        return httpx.MockTransport(handle), writes

    def management_wire(self):
        def handle(request):
            self.assertEqual(request.headers["Authorization"], "Bearer management-key")
            if request.url.path == LOCATION:
                return httpx.Response(200, json=TERMINAL)
            if request.url.path == "/v1/account":
                return httpx.Response(200, json=ACCOUNT)
            if request.url.path == "/v1/account/config":
                return httpx.Response(200, json=CONFIG)
            if request.url.path == "/v1/account/ssh-key":
                if request.method == "PUT":
                    self.assertEqual(request.headers["If-Control-Epoch"], MUTATION.epoch)
                    self.assertEqual(request.headers["Idempotency-Key"], MUTATION.key)
                    self.assertEqual(json.loads(request.content), {"public_key": SSH_KEY["public_key"]})
                else:
                    self.assertEqual(request.method, "GET")
                return httpx.Response(200, json=SSH_KEY)
            self.assertEqual(request.method, "GET")
            self.assertEqual(request.url.path, f"/v1/machines/{MACHINE}/guest-self-delete-operation")
            self.assertEqual(request.headers["If-Control-Epoch"], RECEIPT.control_epoch)
            self.assertEqual(request.headers["Idempotency-Key"], RECEIPT.idempotency_key)
            return httpx.Response(200, json=OPERATION)

        return httpx.MockTransport(handle)

    def check_unknown(self, error, outcome):
        self.assertEqual(error.receipt, RECEIPT)
        self.assertEqual(error.code, "OUTCOME_UNKNOWN")
        self.assertEqual(error.operation_id, None if outcome == "disconnected" else OPERATION["operation_id"])

    def test_sync(self):
        for outcome in ("accepted", "disconnected", "unknown-effect", "truncated-body"):
            with self.subTest(outcome=outcome), GuestClient() as guest, Client("https://platform.invalid", "management-key") as management:
                guest._http.close()
                management._http.close()
                transport, writes = self.guest_wire(outcome)
                guest._http = httpx.Client(base_url="http://guest-relay/v1/", transport=transport)
                management._http = httpx.Client(**http_options("https://platform.invalid", "management-key", 10, None, True),
                                                transport=self.management_wire())
                receipt = guest.prepare_self_delete(intent=MUTATION)
                self.assertEqual(receipt, RECEIPT)
                with self.assertRaises(ValueError):
                    guest.delete_self(confirm="", receipt=receipt)
                self.assertEqual(writes, [])
                if outcome == "accepted":
                    self.assertEqual(guest.delete_self(confirm="current", receipt=receipt), OPERATION)
                else:
                    with self.assertRaises(GuestSelfDeleteUnknownError) as error:
                        guest.delete_self(confirm="current", receipt=receipt)
                    self.check_unknown(error.exception, outcome)
                self.assertEqual(len(writes), 1)
                original = management.operations.guest_self_delete(receipt)
                self.assertEqual(original, OPERATION)
                self.assertEqual(management.operations.get(original["operation_id"]), TERMINAL)
                self.assertEqual(management.account.get(), ACCOUNT)
                self.assertEqual(management.account.config(), CONFIG)
                self.assertEqual(management.account.link_ssh_key(SSH_KEY["public_key"], intent=MUTATION), SSH_KEY)
                self.assertEqual(management.account.ssh_key(), SSH_KEY)

    def test_async(self):
        async def run():
            for outcome in ("accepted", "disconnected", "unknown-effect", "truncated-body"):
                with self.subTest(outcome=outcome):
                    async with AsyncGuestClient() as guest, AsyncClient("https://platform.invalid", "management-key") as management:
                        await guest._http.aclose()
                        await management._http.aclose()
                        transport, writes = self.guest_wire(outcome)
                        guest._http = httpx.AsyncClient(base_url="http://guest-relay/v1/", transport=transport)
                        management._http = httpx.AsyncClient(
                            **http_options("https://platform.invalid", "management-key", 10, None, True), transport=self.management_wire())
                        receipt = await guest.prepare_self_delete(intent=MUTATION)
                        self.assertEqual(receipt, RECEIPT)
                        with self.assertRaises(ValueError):
                            await guest.delete_self(confirm="", receipt=receipt)
                        self.assertEqual(writes, [])
                        if outcome == "accepted":
                            self.assertEqual(await guest.delete_self(confirm="current", receipt=receipt), OPERATION)
                        else:
                            with self.assertRaises(GuestSelfDeleteUnknownError) as error:
                                await guest.delete_self(confirm="current", receipt=receipt)
                            self.check_unknown(error.exception, outcome)
                        self.assertEqual(len(writes), 1)
                        original = await management.operations.guest_self_delete(receipt)
                        self.assertEqual(original, OPERATION)
                        self.assertEqual(await management.operations.get(original["operation_id"]), TERMINAL)
                        self.assertEqual(await management.account.get(), ACCOUNT)
                        self.assertEqual(await management.account.config(), CONFIG)
                        self.assertEqual(await management.account.link_ssh_key(SSH_KEY["public_key"], intent=MUTATION), SSH_KEY)
                        self.assertEqual(await management.account.ssh_key(), SSH_KEY)

        asyncio.run(run())
