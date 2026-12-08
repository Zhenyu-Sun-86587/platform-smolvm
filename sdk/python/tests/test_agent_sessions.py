import inspect
import json
import threading
import unittest

import httpx

from sandbox_platform import AsyncClient, Client, PlatformError, WaitCancelled


class AgentSessionsTest(unittest.IsolatedAsyncioTestCase):
    origin = "https://platform.invalid"

    def setUp(self):
        self.starts, self.messages, self.closes, self.cursors = [], [], [], []
        self.started = False
        self.cancelled = threading.Event()
        self.interruptions = []

    async def test_sync(self):
        with Client(self.origin, "fixture") as client:
            client._http.close()
            client._http = httpx.Client(base_url=self.origin + "/v1/", transport=httpx.MockTransport(self.handle))
            await self.exercise(client)

    async def test_async(self):
        async with AsyncClient(self.origin, "fixture") as client:
            await client._http.aclose()
            client._http = httpx.AsyncClient(base_url=self.origin + "/v1/", transport=httpx.MockTransport(self.handle))
            await self.exercise(client)

    async def exercise(self, client):
        async def call(fn, *args, **kwargs):
            result = fn(*args, **kwargs)
            return await result if inspect.isawaitable(result) else result

        async def collect(items):
            return [item async for item in items] if inspect.isasyncgen(items) else list(items)

        agents = client.agents
        for target in ({}, {"turn_id": "turn"}, {"clear_queue": True}):
            await call(agents.interrupt, "session", **target)
        self.assertEqual(self.interruptions, [{}, {"turn_id": "turn"}, {"clear_queue": True}])
        options = {"revision": 2, "generation": 3}
        op = await call(agents.start_operation, "child", {"harness": "codex", "request_id": "receipt"}, **options)
        self.assertEqual(op["operation_id"], "op_start")
        self.assertFalse(self.started)
        session = await call(agents.start, "child", {"harness": "codex", "request_id": "recover"}, **options)
        self.assertEqual(session["state"], "idle")
        message = await call(agents.send, "session", {"input": "A correction", "when": "now", "request_id": "now"})
        self.assertEqual(message["delivery"], "joined")
        self.assertEqual(self.messages[0]["when"], "now")
        reused = await call(agents.run, "child", {"input": "Continue", "request_id": "work"}, session_id="session")
        self.assertEqual((reused["reason"], reused["reply"], reused["kept"]), ("done", "complete", True))
        self.assertEqual(self.closes, [])
        fresh = await call(agents.run, "child", {"input": "Do work", "request_id": "work"},
                           start={"harness": "codex", "request_id": "run"}, **options)
        self.assertFalse(fresh["kept"])
        self.assertEqual(self.closes, [True])
        kept = await call(agents.run, "child", {"input": "Keep it", "request_id": "work"}, keep=True,
                          start={"harness": "codex", "request_id": "keep"}, **options)
        self.assertTrue(kept["kept"])
        self.assertEqual(self.closes, [True])
        self.assertEqual(self.starts, ["receipt", "recover", "run", "keep"])
        self.assertEqual(sum(message["request_id"] == "now" for message in self.messages), 1)

        with self.assertRaises(WaitCancelled):
            await call(agents.run, "child", {"input": "Join", "request_id": "cancel"}, session_id="session",
                       cancel_event=self.cancelled)
        self.assertEqual(self.closes, [True])
        self.assertEqual([event["seq"] for event in await collect(agents.watch("session", after_seq=9))], [10])
        self.assertEqual(self.cursors, [9])
        self.assertEqual([item["turn_id"] for item in await collect(agents.history("child", session_id="session", since="2026-12-04T00:00:00Z"))], ["turn"])

    def handle(self, request):
        method, path = request.method, request.url.path.removeprefix("/v1/")
        body = json.loads(request.content) if request.content else {}
        receipt = {"operation_id": "op_start", "state": "succeeded", "effect": "applied"}
        if method == "GET" and path == "control":
            return httpx.Response(200, json={"control_epoch": "fixture"})
        if method == "POST" and path == "machines/child/agents":
            self.starts.append(body["request_id"])
            if body["request_id"] == "recover":
                raise httpx.ReadError("lost start response", request=request)
            return httpx.Response(202, json=receipt)
        if method == "GET" and (path.startswith("machines/child/agents/by-request/") or path == "agents/session"):
            return httpx.Response(200, json={"session_id": "session", "operation_id": "op_start", "machine_id": "child",
                                             "state": "idle" if self.started else "starting"})
        if method == "GET" and path == "operations/op_start/wait":
            self.started = True
            return httpx.Response(200, json=receipt)
        if method == "POST" and path == "agents/session/messages":
            self.messages.append(body)
            if body["request_id"] == "now":
                raise httpx.ReadError("lost message response", request=request)
            return httpx.Response(200, json={"request_id": body["request_id"], "delivery": "started"})
        if method == "GET" and path.startswith("agents/session/requests/"):
            request_id = path.rsplit("/", 1)[1]
            receipt = {"request_id": request_id, "message_id": "msg", "delivery": "joined"}
            if request_id == "cancel":
                self.cancelled.set()
            else:
                receipt["target_turn_id"] = "turn"
            return httpx.Response(200, json=receipt)
        if method == "GET" and path == "agents/session/turns/turn":
            return httpx.Response(200, json={"turn_id": "turn", "finish_reason": "done", "last_reply": "complete"})
        if method == "POST" and path == "agents/session/interrupt":
            self.interruptions.append(body)
            return httpx.Response(200, json={"session_id": "session", "state": "running"})
        if method == "POST" and path == "agents/session/close":
            self.closes.append(body["when_done"])
            return httpx.Response(200, json={"session_id": "session", "state": "closed"})
        if method == "GET" and path == "agents/session/events":
            seq = int(request.url.params["after_seq"])
            self.cursors.append(seq)
            return httpx.Response(200, json={"items": [{"seq": seq + 1, "type": "turn.finished"}],
                                             "next_after_seq": seq + 1, "complete": True})
        if method == "GET" and path == "agent-runs":
            self.assertEqual(request.url.params["machine_id"], "child")
            self.assertEqual(request.url.params["session_id"], "session")
            self.assertEqual(request.url.params["since"], "2026-12-04T00:00:00Z")
            return httpx.Response(200, json={"items": [{"session_id": "session", "turn_id": "turn"}]})
        self.fail(f"Unexpected {method} {path}")


class BoxdAgentStreamTest(unittest.IsolatedAsyncioTestCase):
    async def test_watch_reconnects_and_closes_response(self):
        class Stream(httpx.SyncByteStream, httpx.AsyncByteStream):
            def __init__(self, *pages):
                self.pages = pages
                self.closed = False

            def __iter__(self):
                for page in self.pages:
                    data = json.dumps(page).encode() + b"\n"
                    yield data[:8]
                    yield data[8:]

            async def __aiter__(self):
                for chunk in self:
                    yield chunk

            def close(self):
                self.closed = True

            async def aclose(self):
                self.close()

        for client_type in (Client, AsyncClient):
            client = client_type(AgentSessionsTest.origin, "fixture")
            streams, cursors, gaps = [], [], []

            def handle(request):
                self.assertEqual(request.headers["accept"], "application/x-ndjson")
                after = int(request.url.params["after_seq"])
                cursors.append(after)
                if after == 1:
                    stream = Stream({"gap": True, "resume_after_seq": 3, "items": [{"seq": 4}], "next_after_seq": 4})
                else:
                    stream = Stream({"items": [{"seq": 4}, {"seq": 5}], "next_after_seq": 5})
                streams.append(stream)
                return httpx.Response(200, headers={"Content-Type": "application/x-ndjson"}, stream=stream)

            options = {"base_url": AgentSessionsTest.origin + "/v1/", "transport": httpx.MockTransport(handle)}
            if client_type is Client:
                from contextlib import closing

                client._http.close()
                client._http = httpx.Client(**options)
                with client, closing(client.agents.watch("session", after_seq=1, on_gap=gaps.append)) as events:
                    seen = [next(events)["seq"], next(events)["seq"]]
            else:
                from contextlib import aclosing

                await client._http.aclose()
                client._http = httpx.AsyncClient(**options)
                async with client, aclosing(client.agents.watch("session", after_seq=1, on_gap=gaps.append)) as events:
                    seen = [(await anext(events))["seq"], (await anext(events))["seq"]]
            self.assertEqual(seen, [4, 5])
            self.assertEqual(cursors, [1, 4])
            self.assertEqual(gaps, [3])
            self.assertTrue(all(stream.closed for stream in streams))


    def test_watch_reports_terminal_read_error_without_retry(self):
        calls = 0

        def handle(_request):
            nonlocal calls
            calls += 1
            frames = [
                {"items": [{"seq": 1}], "next_after_seq": 1},
                {"error": {"status": 503, "code": "AGENT_EVENT_READ_FAILED", "message": "read failed"}},
            ]
            data = "".join(json.dumps(frame) + "\n" for frame in frames)
            return httpx.Response(200, headers={"Content-Type": "application/x-ndjson"}, content=data)

        with Client(AgentSessionsTest.origin, "fixture") as client:
            client._http.close()
            client._http = httpx.Client(base_url=AgentSessionsTest.origin + "/v1/", transport=httpx.MockTransport(handle))
            stream = client.agents.watch("session")
            self.assertEqual(next(stream)["seq"], 1)
            with self.assertRaises(PlatformError) as error:
                next(stream)
            self.assertEqual(error.exception.code, "AGENT_EVENT_READ_FAILED")
        self.assertEqual(calls, 1)


class BoxdAgentLoginTest(unittest.IsolatedAsyncioTestCase):
    async def test_provider_authorization(self):
        from unittest.mock import patch

        for client_type in (Client, AsyncClient):
            polls = 0

            def handle(request):
                nonlocal polls
                parts = request.url.path.split("/")
                if parts[-1] == "control":
                    return httpx.Response(200, json={"control_epoch": "fixture"})
                if parts[-1] == "agent-accounts":
                    return httpx.Response(200, json={"items": [{"provider": "claude-code", "connected": True}]})
                body = json.loads(request.content)
                if parts[-1] == "start":
                    self.assertEqual(body["method"], "device_code" if parts[-2] == "codex" else "oauth_pkce")
                    return httpx.Response(200, json={"flow_id": "flow"})
                if parts[-1] == "poll":
                    polls += 1
                    self.assertEqual(body, {"flow_id": "flow"})
                    if polls == 1:
                        return httpx.Response(202, json={"status": "pending", "interval": 1})
                elif parts[-1] == "complete":
                    self.assertEqual(body, {"flow_id": "flow", "code": "fixture"})
                else:
                    self.assertEqual(request.method, "DELETE")
                    return httpx.Response(200, json={"disconnected": True})
                return httpx.Response(200, json={"connected": True})

            async def exercise(agents):
                async def call(fn, *args):
                    result = fn(*args)
                    return await result if inspect.isawaitable(result) else result

                for provider in ("codex", "claude", "antigravity"):
                    self.assertEqual((await call(agents.start_login, provider))["flow_id"], "flow")
                self.assertTrue((await call(agents.wait_for_login, "codex", "flow"))["connected"])
                self.assertEqual(polls, 2)
                for provider in ("claude", "antigravity"):
                    self.assertTrue((await call(agents.complete_login, provider, "flow", "fixture"))["connected"])
                self.assertTrue((await call(agents.get_login, "claude"))["connected"])
                self.assertTrue((await call(agents.logout, "claude"))["disconnected"])

            client = client_type(AgentSessionsTest.origin, "fixture")
            options = {"base_url": AgentSessionsTest.origin + "/v1/", "transport": httpx.MockTransport(handle)}
            with patch("sandbox_platform.agent_sessions._login_wait_delay", return_value=0) as delay:
                if client_type is Client:
                    client._http.close()
                    client._http = httpx.Client(**options)
                    with client:
                        await exercise(client.agents)
                else:
                    await client._http.aclose()
                    client._http = httpx.AsyncClient(**options)
                    async with client:
                        await exercise(client.agents)
                self.assertEqual(delay.call_args.args[0]["interval"], 1)

    async def test_multi_account_and_machine_assignment(self):
        for client_type in (Client, AsyncClient):
            seen = []

            def handle(request):
                path = request.url.path
                seen.append((request.method, path))
                if path.endswith("/control"):
                    return httpx.Response(200, json={"control_epoch": "fixture"})
                if request.method == "GET" and path == "/v1/agent-accounts":
                    return httpx.Response(200, json={"items": [{"provider": "codex", "connected": True, "account_count": 2}]})
                if request.method == "POST" and path == "/v1/agent-accounts/codex/complete":
                    body = json.loads(request.content)
                    self.assertEqual(body["method"], "import")
                    self.assertEqual(body["label"], "Work")
                    return httpx.Response(200, json={"provider": "codex", "connected": True, "account_count": 2})
                if request.method == "PATCH" and path == "/v1/agent-accounts/codex/agacct_2":
                    return httpx.Response(200, json={"provider": "codex", "default_account_id": "agacct_2"})
                if request.method == "POST" and path == "/v1/agent-accounts/codex/agacct_2/sync":
                    body = json.loads(request.content)
                    self.assertEqual(body["machine_ids"], ["m_1"])
                    return httpx.Response(200, json={"provider": "codex", "account_id": "agacct_2", "results": [{"machine_id": "m_1", "synced": True}]})
                if request.method == "GET" and path == "/v1/machines/m_1/agent-auth":
                    return httpx.Response(200, json={"machine_id": "m_1", "items": [{"provider": "codex", "assignment_mode": "account", "assigned_account_id": "agacct_2"}]})
                if request.method == "PUT" and path == "/v1/machines/m_1/agent-auth/codex":
                    body = json.loads(request.content)
                    self.assertEqual(body, {"mode": "account", "account_id": "agacct_2", "sync": True})
                    return httpx.Response(200, json={"machine_id": "m_1", "items": [{"provider": "codex", "assignment_mode": "account", "assigned_account_id": "agacct_2", "synced": True}]})
                if request.method == "POST" and path == "/v1/machines/m_1/agent-auth/sync":
                    return httpx.Response(200, json={"machine_id": "m_1", "items": [{"provider": "codex", "synced": True}]})
                if request.method == "DELETE" and path == "/v1/agent-accounts/codex/agacct_2":
                    return httpx.Response(200, json={"provider": "codex", "account_id": "agacct_2", "disconnected": True})
                raise AssertionError(f"Unexpected {request.method} {path}")

            async def exercise(agents):
                async def call(fn, *args, **kwargs):
                    result = fn(*args, **kwargs)
                    return await result if inspect.isawaitable(result) else result

                self.assertEqual((await call(agents.list_logins))["items"][0]["account_count"], 2)
                self.assertTrue((await call(agents.import_login, "codex", credentials_json={"access_token": "tok"}, label="Work"))["connected"])
                self.assertEqual((await call(agents.update_login_account, "codex", "agacct_2", label="Team", is_default=True))["default_account_id"], "agacct_2")
                self.assertEqual((await call(agents.deploy_login_account, "codex", "agacct_2", machine_ids=["m_1"], assign=True))["account_id"], "agacct_2")
                self.assertEqual((await call(agents.get_machine_auth, "m_1"))["machine_id"], "m_1")
                self.assertTrue((await call(agents.assign_machine_auth, "m_1", "codex", account_id="agacct_2"))["items"][0]["synced"])
                self.assertTrue((await call(agents.sync_machine_auth, "m_1", provider="codex", account_id="agacct_2"))["items"][0]["synced"])
                self.assertTrue((await call(agents.logout, "codex", account_id="agacct_2"))["disconnected"])

            client = client_type(AgentSessionsTest.origin, "fixture")
            options = {"base_url": AgentSessionsTest.origin + "/v1/", "transport": httpx.MockTransport(handle)}
            if client_type is Client:
                client._http.close()
                client._http = httpx.Client(**options)
                with client:
                    await exercise(client.agents)
            else:
                await client._http.aclose()
                client._http = httpx.AsyncClient(**options)
                async with client:
                    await exercise(client.agents)
            self.assertIn(("PUT", "/v1/machines/m_1/agent-auth/codex"), seen)
            self.assertIn(("POST", "/v1/agent-accounts/codex/agacct_2/sync"), seen)


class BoxdAgentRunEventsTest(unittest.IsolatedAsyncioTestCase):
    async def test_run_delivers_only_own_turn_events_before_result(self):
        from unittest.mock import AsyncMock

        for client_type in (Client, AsyncClient):
            cursors, seen = [], []

            def handle(request):
                path = request.url.path.removeprefix("/v1/")
                response = None
                if path == "control":
                    response = {"control_epoch": "fixture"}
                elif path == "agents/session":
                    response = {"machine_id": "machine", "state": "running", "last_seq": 10}
                elif path == "agents/session/messages":
                    response = {"request_id": "work", "delivery": "queued"}
                elif path == "agents/session/requests/work":
                    response = {"request_id": "work", "delivery": "started", "target_turn_id": "ours"}
                elif path == "agents/session/turns/ours":
                    response = {"turn_id": "ours"}
                    if "turn.finished" in seen:
                        response.update(finish_reason="done", last_reply="answer")
                elif path == "agents/session/events":
                    self.assertEqual(request.headers["accept"], "application/x-ndjson")
                    after = int(request.url.params["after_seq"])
                    cursors.append(after)
                    if after == 10:
                        items = [{"seq": 11, "turn_id": "theirs", "type": "turn.finished"},
                                 {"seq": 12, "turn_id": "ours", "type": "turn.started"}]
                    else:
                        self.assertEqual(seen, ["turn.started"])
                        items = [{"seq": 13, "turn_id": "ours", "type": "message.delta"},
                                 {"seq": 14, "turn_id": "ours", "type": "turn.finished"}]
                    payload = json.dumps({"items": items, "next_after_seq": items[-1]["seq"]}) + "\n"
                    return httpx.Response(200, headers={"Content-Type": "application/x-ndjson"}, content=payload)
                self.assertIsNotNone(response, path)
                return httpx.Response(200, json=response)

            def on_event(event):
                seen.append(event["type"])

            client = client_type(AgentSessionsTest.origin, "fixture")
            options = {"base_url": AgentSessionsTest.origin + "/v1/", "transport": httpx.MockTransport(handle)}
            args = ("machine", {"input": "work", "request_id": "work"})
            if client_type is Client:
                client._http.close()
                client._http = httpx.Client(**options)
                with client:
                    result = client.agents.run(*args, session_id="session", on_event=on_event)
            else:
                await client._http.aclose()
                client._http = httpx.AsyncClient(**options)
                async with client:
                    result = await client.agents.run(*args, session_id="session", on_event=AsyncMock(side_effect=on_event))
            self.assertEqual(cursors, [10, 12])
            self.assertEqual(seen, ["turn.started", "message.delta", "turn.finished"])
            self.assertEqual((result["turn"]["turn_id"], result["reason"], result["reply"]), ("ours", "done", "answer"))
