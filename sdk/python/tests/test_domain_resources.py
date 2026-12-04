"""Public domain resources preserve the backend proof, receipt and access contracts."""

import inspect
import json
import unittest

import httpx

from sandbox_platform import (
    AsyncClient, AsyncGuestClient, AsyncGuestLocalBridgeResource, Client, ComposioExecutionUnknown,
    DeviceExchangeProof,
    GuestClient, GuestLocalBridgeResource, Mutation, PlatformError, UnknownOutcomeError,
)


_ORIGIN = "https://platform.invalid"
_INTENT = Mutation("fixture-epoch", "fixture-intent")
_SESSION_COOKIES = {"__Host-sandbox-session": "synthetic-owner-session"}


class _TruncatedBody(httpx.SyncByteStream, httpx.AsyncByteStream):
    def __iter__(self):
        yield b'{"id":'
        raise httpx.ReadError("fixture closed early")

    async def __aiter__(self):
        yield b'{"id":'
        raise httpx.ReadError("fixture closed early")


class DomainsContract(unittest.IsolatedAsyncioTestCase):
    async def test_sync(self):
        with Client(_ORIGIN, cookies=_SESSION_COOKIES, csrf_token="fixture-csrf") as client:
            client._http.close()
            client._http = httpx.Client(**self.transport_options(client))
            await self.exercise(client)

    async def test_async(self):
        async with AsyncClient(_ORIGIN, cookies=_SESSION_COOKIES, csrf_token="fixture-csrf") as client:
            await client._http.aclose()
            client._http = httpx.AsyncClient(**self.transport_options(client))
            self.assertTrue(inspect.iscoroutinefunction(client.machines.spec.apply))
            self.assertTrue(inspect.iscoroutinefunction(client.automations.start))
            await self.exercise(client)

    def transport_options(self, client):
        return {
            "base_url": _ORIGIN + "/v1/", "headers": client._http.headers, "cookies": client._http.cookies,
            "transport": httpx.MockTransport(self.handle),
        }

    async def exercise(self, client):
        self.automation_posts = 0
        self.proof = DeviceExchangeProof.generate()

        async def call(fn, *args, **kwargs):
            result = fn(*args, **kwargs)
            return await result if inspect.isawaitable(result) else result

        self.assertRegex(client.machines.suggest_name(),
                         r"^(amber|bright|calm|clear|quiet|silver)-(cedar|cloud|field|lake|pine|river)-[a-z0-9]{1,4}$")
        self.assertIsNone((await call(client.regions.list))["default_zone"])
        self.assertEqual((await call(client.machines.usage, "m"))["source"], "worker")
        self.assertEqual((await call(client.account.usage))["availability"], "unavailable")
        selected = await call(client.credential_accounts.get_selection, "git", "github", machine_id="m")
        self.assertEqual(selected["effective"], {"source": "guest"})
        selection = await call(client.credential_accounts.set_selection, "git", "github", "guest",
                               revision=4, machine_id="m", intent=_INTENT)
        self.assertEqual(selection, {"mode": "guest", "revision": 5})
        trust = await call(client.environment.install_host_bound_trust, "m", revision=5, execution_epoch=7,
                           confirm=True, intent=_INTENT)
        self.assertEqual(trust["status"], "installed")
        self.assertEqual((await call(client.migrations.start, "m", "worker-b", mode="live",
                                     revision=5, intent=_INTENT))["operation_id"], "op_migration")
        self.assertEqual((await call(client.migrations.get, "m", "op_migration"))["connections"], "reconnect")
        egress = await call(client.networks.get_egress_allowlist, "m")
        self.assertEqual(egress, {"available": True, "entries": ["203.0.113.9"], "revision": 8})
        operation = await call(client.networks.set_egress_allowlist, "m", ["none"], revision=8, intent=_INTENT)
        self.assertEqual(operation["operation_id"], "op_egress")
        with self.assertRaises(PlatformError) as rejected:
            await call(client.machines.set_bot_protection, "m", "on", revision=3, intent=_INTENT)
        self.assertEqual(rejected.exception.code, "CAPABILITY_NOT_VERIFIED")
        self.assertFalse((await call(client.machines.storage.get, "m"))["bucket_supported"])
        with self.assertRaises(PlatformError) as rejected:
            await call(client.machines.storage.configure, "m", backend="bucket", revision=5, generation=8, intent=_INTENT)
        self.assertEqual(rejected.exception.capability, "bucket_storage")
        self.assertEqual(rejected.exception.reason_code, "ONLINE_BUCKET_STORAGE_UNAVAILABLE")
        with self.assertRaises(PlatformError) as missing_project:
            await call(client.integrations.catalogue, "github", "fixture")
        self.assertEqual(missing_project.exception.code, "COMPOSIO_CONFIGURATION_REQUIRED")
        with self.assertRaises(ComposioExecutionUnknown) as unknown_tool:
            await call(client.integrations.invoke, "github", "TOOL_FIXTURE", "fixture", {"limit": 1}, intent=_INTENT)
        self.assertEqual(unknown_tool.exception.execution_id, _INTENT.key)
        self.assertEqual(unknown_tool.exception.execution["state"], "unknown")
        with self.assertRaises(UnknownOutcomeError) as lost:
            await call(client.automations.start, "m", "/tmp/fixture.run.ts", revision=5, generation=8, intent=_INTENT)
        self.assertEqual(lost.exception.run_id, "arun_fixture")
        self.assertEqual(lost.exception.intent, _INTENT)
        run = await call(client.automations.by_request, "m", lost.exception.intent.key)
        self.assertEqual(run["id"], lost.exception.run_id)
        self.assertEqual(self.automation_posts, 1)
        self.assertEqual((await call(client.automations.run, run["id"]))["state"], "exited")
        capture = await call(client.snapshots.create, "m", "example", staged=True, managed_automations=True,
                             revision=5, generation=8, intent=_INTENT)
        self.assertEqual(capture["operation_id"], "op_capture")
        branch = await call(client.machines.agents.branch, "m", "as_source", "op_fork",
                            revision=5, generation=8, intent=_INTENT)
        self.assertEqual(branch["operation_id"], "op_branch")
        await call(client.device_authorizations.start, "fixture", "linux", "0.1.0", proof=self.proof)
        await call(client.device_authorizations.review, "da_test", "ABCD-EFGH")
        await call(client.device_authorizations.decide, "da_test", "ABCD-EFGH", approve=True, intent=_INTENT)
        exchange = await call(client.device_authorizations.exchange, "da_test", proof=self.proof)
        self.assertEqual(exchange["credential"], "synthetic-device")
        with GuestClient() as guest:
            self.assertIsInstance(guest.local_bridge, GuestLocalBridgeResource)
        async with AsyncGuestClient() as guest:
            self.assertIsInstance(guest.local_bridge, AsyncGuestLocalBridgeResource)

    def handle(self, request):
        path = request.url.path.removeprefix("/v1/")
        route = (request.method, path)
        body = json.loads(request.content) if request.content else None
        if route == ("GET", "account/config"):
            return httpx.Response(200, json={"default_zone": None, "placement": {"workers": [], "route_domains": []}})
        if route == ("GET", "machines/m/metrics"):
            return httpx.Response(200, json={"source": "worker"})
        if route == ("GET", "system/metrics"):
            return httpx.Response(200, json={"availability": "unavailable", "issues": []})
        if route == ("GET", "machines/m/credential-account-selections/git/github"):
            return httpx.Response(200, json={"mode": "inherit", "revision": 4, "effective": {"source": "guest"}})
        if route == ("GET", "machines/m/migrations/op_migration"):
            return httpx.Response(200, json={"migration_id": "op_migration", "connections": "reconnect"})
        if route == ("GET", "integrations/composio/catalogue"):
            self.assertEqual(dict(request.url.params), {"toolkit": "github", "connection": "fixture"})
            return httpx.Response(409, json={"error": {"code": "COMPOSIO_CONFIGURATION_REQUIRED"}})
        if route == ("GET", "machines/m/storage"):
            return httpx.Response(200, json={"backend": "file", "bucket_supported": False})
        if route == ("GET", "machines/m/egress-allowlist"):
            return httpx.Response(200, json={"available": True, "entries": ["203.0.113.9"], "revision": 8})
        if route in (
            ("GET", "machines/m/automation-runs/by-request/fixture-intent"), ("GET", "automation-runs/arun_fixture"),
        ):
            return httpx.Response(200, json={"id": "arun_fixture", "state": "exited"})
        if path.startswith("auth/device-authorizations"):
            self.assertNotIn("Authorization", request.headers)
            if path.endswith(("/decision", "/review")):
                self.assertEqual(request.headers["Origin"], _ORIGIN)
                self.assertEqual(request.headers["X-CSRF-Token"], "fixture-csrf")
                self.assertEqual(request.headers["Cookie"], "__Host-sandbox-session=synthetic-owner-session")
            if route == ("POST", "auth/device-authorizations"):
                self.assertEqual(body["exchange_challenge"], self.proof.challenge)
                self.assertNotIn("exchange_proof", body)
                return httpx.Response(201, json={"authorization_id": "da_test", "state": "pending"})
            if path.endswith("/review"):
                self.assertEqual(body, {"user_code": "ABCD-EFGH"})
                return httpx.Response(200, json={"state": "pending"})
            if path.endswith("/exchange"):
                self.assertEqual(body, {"exchange_proof": self.proof.value})
                return httpx.Response(200, json={"credential": "synthetic-device"})

        self.assertEqual(request.headers["Idempotency-Key"], "fixture-intent")
        self.assertEqual(request.headers["If-Control-Epoch"], "fixture-epoch")
        if route == ("POST", "machines/m/automations/run"):
            self.automation_posts += 1
            self.assertEqual(request.headers["If-Match"], '"5"')
            self.assertEqual(body, {"entry_path": "/tmp/fixture.run.ts", "args": [], "expected_generation": 8})
            return httpx.Response(202, headers={"Location": "/v1/automation-runs/arun_fixture"}, stream=_TruncatedBody())

        cases = {
            ("PUT", "machines/m/egress-allowlist"): (
                8, {"entries": ["none"]}, 202, {"operation_id": "op_egress"},
            ),
            ("POST", "integrations/composio/tools/TOOL_FIXTURE/execute"): (
                None, {"toolkit": "github", "connection": "fixture", "arguments": {"limit": 1}}, 200,
                {"id": "fixture-intent", "state": "unknown", "effect": "unknown"},
            ),
            ("PUT", "machines/m/credential-account-selections/git/github"): (
                None, {"mode": "guest", "revision": 4}, 200, {"mode": "guest", "revision": 5},
            ),
            ("POST", "machines/m/environment/host-bound-trust"): (
                5, {"install_ca": True, "expected_execution_epoch": 7}, 200, {"status": "installed", "execution_epoch": 7, "ca_sha256": "a" * 64},
            ),
            ("POST", "machines/m/migrations"): (
                5, {"target_worker_id": "worker-b", "mode": "live"}, 202, {"operation_id": "op_migration"},
            ),
            ("PUT", "machines/m/ingress/settings"): (
                3, {"bot_protection": "on"}, 409, {"error": {"code": "CAPABILITY_NOT_VERIFIED"}},
            ),
            ("PUT", "machines/m/storage"): (
                5, {"backend": "bucket", "expected_generation": 8}, 409, {"error": {
                    "code": "CAPABILITY_UNSUPPORTED", "capability": "bucket_storage",
                    "reason_code": "ONLINE_BUCKET_STORAGE_UNAVAILABLE",
                }},
            ),
            ("POST", "machines/m/snapshots"): (
                5, {"name": "example", "staged": True, "purpose": "clone", "capture_mode": "vm",
                    "managed_automations": True, "expected_generation": 8}, 202, {"operation_id": "op_capture"},
            ),
            ("POST", "machines/m/agents"): (
                5, {"source_session_id": "as_source", "fork_operation_id": "op_fork", "request_id": "fixture-intent",
                    "expected_generation": 8}, 202, {"operation_id": "op_branch"},
            ),
            ("POST", "auth/device-authorizations/da_test/decision"): (
                None, {"user_code": "ABCD-EFGH", "decision": "approved"}, 200, {"state": "approved"},
            ),
        }
        self.assertIn(route, cases)
        revision, expected, status, response = cases[route]
        self.assertEqual(request.headers.get("If-Match"), None if revision is None else f'"{revision}"')
        self.assertEqual(body, expected)
        return httpx.Response(status, json=response)
