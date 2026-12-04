import inspect
import json
import threading
import unittest

import httpx

from sandbox_platform import AsyncClient, Client, WaitCancelled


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
