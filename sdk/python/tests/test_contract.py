"""Run with PYTHONPATH=sdk/python python3 -m unittest discover -s sdk/python/tests -v."""

import asyncio
import base64
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import inspect
import json
from pathlib import Path
import socket
import socketserver
import tempfile
from threading import Event, Thread
import time
import unittest
from unittest.mock import patch
from urllib.parse import parse_qs, urlsplit

import httpx

from sandbox_platform import (
    AsyncClient, AsyncGuestClient, Client, GuestClient, GuestError, Mutation, OperationCancelledError,
    OperationError, OperationPartialError, OperationUnknownError, PlatformError, ProcessError,
    UnknownOutcomeError, WaitCancelled, WaitTimeout,
)


_MACHINE = {"machine_id": "machine", "revision": 7, "binding_generation": 4}
_INTENT = Mutation("epoch", "same-original-key")
_PAYLOAD = b"0123456789"
_OP = {"operation_id": "op", "state": "succeeded", "effect": "applied", "result": {"id": "task"}}


class API(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def respond(self, body, status=200, content_type="application/json"):
        if content_type == "application/json":
            body = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def truncated_response(self, location, status=202):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", "100")
        self.send_header("Location", location)
        self.end_headers()
        self.wfile.write(b'{"receipt":')
        self.close_connection = True

    def dispatch(self):
        route = urlsplit(self.path)
        path = route.path
        query = parse_qs(route.query)
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length) if length else b""
        self.server.requests.append((self.command, path, query, self.headers, body))
        if path == "/v1/control":
            return self.respond({"control_epoch": "epoch"})
        if path == "/v1/machines" and self.command == "GET":
            cursor = query.get("cursor", [""])[0]
            return self.respond({
                "items": [_MACHINE if cursor == "" else {"machine_id": "second"}],
                "next_cursor": "after-machine" if cursor == "" else "",
            })
        if path == "/v1/machines" and self.command == "POST":
            name = json.loads(body)["name"]
            if name == "lost":
                self.close_connection = True
                return
            if name == "accepted":
                return self.truncated_response("/v1/operations/op-accepted")
            if name == "untrusted":
                return self.truncated_response("https://different.example/v1/operations/op-other")
            return self.respond(_OP, status=202)
        if path == "/v1/machines/machine":
            return self.respond(_OP if self.command == "DELETE" else _MACHINE, status=202 if self.command == "DELETE" else 200)
        if path in {"/v1/machines/machine/stop", "/v1/machines/machine/tasks"} and self.command == "POST":
            return self.respond(_OP, status=202)
        if path == "/v1/operations/pending/cancel":
            return self.respond({"operation_id": "pending", "state": "cancelled", "effect": "none"})
        if path == "/v1/operations/op":
            return self.respond(_OP)
        if path == "/v1/machines/machine/wait":
            identity = {"instance_id": "vm-instance", "incarnation_id": "incarnation"}
            binding = {"status": "current", "binding_generation": 4, "runtime_bundle_id": "bundle",
                       "runtime_instance_object_id": identity["instance_id"], "incarnation_id": identity["incarnation_id"],
                       "execution_epoch": 5}
            machine = {**_MACHINE, "power_state": "running", "guest_management_status": "ready"}
            if query == {"until": ["change"], "after_revision": ["0"]}:
                binding["guest_management_evidence"] = {"ssh_execution": {**identity, "execution_epoch": 4}}
                return self.respond({**machine, "binding": binding, "ready": False, "readiness_revision": 6})
            if query in ({"until": ["change"], "after_revision": ["6"]}, {"until": ["ready"]}):
                binding["guest_management_evidence"] = {"ssh_execution": {**identity, "execution_epoch": 5}}
                return self.respond({**machine, "binding": binding, "ready": True, "readiness_revision": 9})
            return self.respond({}, 400)
        if path.startswith("/v1/operations/") and path.endswith("/wait"):
            ident = path.split("/")[-2]
            if ident == "held":
                self.server.held.set()
                self.connection.settimeout(3)
                if self.connection.recv(1) == b"":
                    self.server.released.set()
                self.close_connection = True
                return
            if ident == "updates":
                if query == {"until": ["change"], "after_revision": ["0"]}:
                    return self.respond({**_OP, "state": "observing", "revision": 7})
                if query == {"until": ["change"], "after_revision": ["7"]}:
                    return self.respond({**_OP, "revision": 8})
            if query != {"until": ["terminal"]}:
                return self.respond({}, 400)
            state, effect = {
                "partial": ("succeeded", "partial"), "unknown": ("recovery_required", "unknown"),
                "cancelled": ("cancelled", "none"), "failed": ("failed", "none"),
                "pending": ("cancelled", "none"), "slow": ("succeeded", "applied"),
            }.get(ident, ("succeeded", "applied"))
            if ident == "slow":
                time.sleep(0.2)
            return self.respond({
                **_OP, "state": state, "effect": effect,
                "operation_id": ident, "children": [{"machine_id": "child"}],
            })
        if path in ("/v1/tasks/updates", "/v1/execs/updates"):
            if not query:
                return self.respond({"state": "running", "done": False})
            if query == {"after_state": ["running"]}:
                return self.respond({"state": "succeeded", "done": True})
            return self.respond({}, 400)
        if path == "/v1/tasks/task":
            return self.respond({"id": "task", "machine_id": "machine", "state": "succeeded", "exit_code": 0})
        if path == "/v1/tasks/task/output":
            return self.respond({"start": 1, "next": 4, "data_base64": "dHNr", "gap": False, "complete": True})
        if path == "/v1/tasks/task/cancel":
            return self.respond(_OP, status=202)
        if path == "/v1/machines/machine/execs" or path == "/v1/execs/exec":
            if self.command == "POST" and json.loads(body)["argv"] == ["/bin/accepted"]:
                return self.truncated_response("/v1/execs/exec-accepted", status=200)
            return self.respond({
                "exec_id": "exec", "machine_id": "machine", "state": "exited", "exit_code": 7,
                "output": [], "done": True, "next": 0, "end": 3,
            })
        if path == "/v1/execs/exec/output":
            return self.respond({
                "exec_id": "exec", "state": "exited", "exit_code": 7, "next": 3, "end": 3, "done": True,
                "output": [{"stream": "stderr", "offset": 0, "data": "ZXJy"}],
            })
        if path == "/v1/machines/machine/files/list":
            return self.respond({"items": [{"name": "test"}]})
        if path == "/v1/machines/machine/files":
            if self.command == "PUT":
                return self.respond({"upload_id": "upload", "state": "committed", "size": len(body)})
            return self.respond(_PAYLOAD, content_type="application/octet-stream")
        if path == "/v1/events":
            cursor = self.headers.get("Last-Event-ID")
            if cursor == "stale":
                return self.respond({"error": {
                    "code": "EVENT_CURSOR_EXPIRED", "request_id": "request-410", "message": "cursor expired",
                }}, 410)
            first = b'id: epoch:1\nevent: operation\ndata: {"state":"queued"}\n\n'
            final = b'id: epoch:2\nevent: operation\ndata: {"state":"succeeded"}\n\n'
            if cursor is None:
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Content-Length", str(len(first) + len(final)))
                self.end_headers()
                self.wfile.write(first)
                self.close_connection = True
                return
            return self.respond(first + final, content_type="text/event-stream")
        if path == "/v1/snapshot-names/base/versions":
            return self.respond({"name": "base", "alias_revision": 3, "items": []})
        if path == "/v1/snapshot-names/base/current":
            return self.respond({"name": "base", "current_snapshot_id": "snap", "alias_revision": 4})
        if path.startswith("/v1/guest/") or self.server.guest:
            return self.guest_route(path, query, body)
        return self.respond({"error": {"code": "NOT_FOUND", "request_id": "request-404"}}, 404)

    def guest_route(self, path, query, body):
        if path == "/v1/guest/identity":
            return self.respond({"version": 1, "machine_id": "self", "execution_epoch": 8})
        if path == "/v1/guest/credential":
            selector = json.loads(body)
            self.server.minted.append(selector)
            exp = datetime.now(timezone.utc) + timedelta(minutes=3)
            token = "sbg_" + f"{len(self.server.minted):043d}"
            return self.respond({"token": token, "expires_at": exp.isoformat()})
        if path == "/v1/guest/operation":
            return self.respond(_OP)
        return self.respond({"error": {"code": "NOT_FOUND", "request_id": "request-404"}}, 404)

    do_GET = do_POST = do_PUT = do_DELETE = dispatch


class RelayAPI(API):
    def dispatch(self):
        path = urlsplit(self.path).path
        if path in {"/v1/machines/machine", "/v1/machines"} and self.server.reject_next:
            self.server.reject_next = False
            body = self.rfile.read(int(self.headers.get("Content-Length", "0"))) or b""
            self.server.requests.append((self.command, path, {}, self.headers, body))
            return self.respond({"error": {"code": "UNAUTHENTICATED", "effect": "none"}}, 401)
        return super().dispatch()

    do_GET = do_POST = do_PUT = do_DELETE = dispatch


class UnixHTTPServer(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True


@contextmanager
def running_server(server, *, guest=False):
    server.requests = []
    server.minted = []
    server.reject_next = False
    server.guest = guest
    with server:
        worker = Thread(target=server.serve_forever, daemon=True, kwargs={"poll_interval": 0.01})
        worker.start()
        try:
            yield server
        finally:
            server.shutdown()
            worker.join()


async def invoke(method, *args, **kwargs):
    """Run the same assertions against the ordinary sync and async entry points."""
    value = method(*args, **kwargs)
    if inspect.isawaitable(value):
        return await value
    if hasattr(value, "__aiter__"):
        return [item async for item in value]
    if inspect.isgenerator(value):
        return list(value)
    return value


async def check_held_cancel(self, client, server):
    server.held, server.released = Event(), Event()
    if isinstance(client, AsyncClient):
        stop = asyncio.Event()
        loop = asyncio.get_running_loop()

        def pulse():
            stop.set()
            stop.clear()  # A registered asyncio waiter still receives this edge.

        def notify():
            loop.call_soon_threadsafe(pulse)
    else:
        stop = Event()
        notify = stop.set
    canceller = Thread(target=lambda: server.held.wait(2) and notify())
    canceller.start()
    try:
        with self.assertRaises(WaitCancelled):
            await invoke(client.operations.wait, "held", cancel_event=stop, timeout=2)
        self.assertTrue(server.released.wait(1))
    finally:
        canceller.join()
    stop.set()
    with self.assertRaises(WaitCancelled):
        await invoke(client.operations.wait, "held", cancel_event=stop)
    self.assertEqual(sum(path == "/v1/operations/held/wait" for _, path, *_ in server.requests), 1)


class ManagementContract(unittest.TestCase):
    def test_sync(self):
        with running_server(ThreadingHTTPServer(("127.0.0.1", 0), API)) as server:
            url = f"http://127.0.0.1:{server.server_port}"
            with Client(url, "owner-token", connect_timeout=1) as client:
                asyncio.run(self.scenario(client, server))
                cancel = Event()
                cancel.set()
                with self.assertRaises(WaitCancelled) as stopped:
                    client.operations.wait("pending", cancel_event=cancel)
                self.assertEqual(stopped.exception.operation_id, "pending")
            self.assertTrue(client._http.is_closed)

    def test_async(self):
        with running_server(ThreadingHTTPServer(("127.0.0.1", 0), API)) as server:
            url = f"http://127.0.0.1:{server.server_port}"

            async def run():
                async with AsyncClient(url, "owner-token", connect_timeout=1) as client:
                    await self.scenario(client, server)
                    before = len(server.requests)
                    observation = asyncio.create_task(client.operations.wait("slow"))
                    # The server delays its response. The loop is free to run
                    # user code and cancel only the local HTTP observation.
                    await asyncio.sleep(0.02)
                    self.assertFalse(observation.done())
                    self.assertGreater(len(server.requests), before)
                    observation.cancel()
                    with self.assertRaises(asyncio.CancelledError):
                        await observation
                    self.assertFalse(any(path == "/v1/operations/slow/cancel" for _, path, *_ in server.requests))
                self.assertTrue(client._http.is_closed)

            asyncio.run(run())

    async def scenario(self, client, server):
        await check_held_cancel(self, client, server)
        readiness = []
        await invoke(client.machines.wait_ready, "machine", on_update=lambda value: readiness.append(value["readiness_revision"]))
        self.assertEqual(readiness, [6, 9])
        for resource in (client.execs, client.tasks, client.operations):
            updates = []
            await invoke(resource.wait, "updates", on_update=lambda snapshot: updates.append(snapshot["state"]))
            self.assertEqual(updates, ["observing" if resource is client.operations else "running", "succeeded"])
        operation = await invoke(client.machines.create, {"name": "scenario"}, intent=_INTENT)
        self.assertEqual(await invoke(client.operations.wait_success, operation["operation_id"]), _OP | {
            "children": [{"machine_id": "child"}],
        })
        machines = await invoke(client.machines.list, limit=1)
        self.assertEqual([machine["machine_id"] for machine in machines], ["machine", "second"])
        exec_result = await invoke(client.execs.start, "machine", {"argv": ["/bin/true"]}, intent=_INTENT, revision=7)
        self.assertEqual(exec_result["exec_id"], "exec")
        chunks = await invoke(client.execs.output, "exec")
        self.assertEqual(server.requests[-1][2]["wait"], ["true"])
        self.assertEqual(base64.b64decode(chunks[0]["output"][0]["data"]), b"err")
        with self.assertRaises(ProcessError) as failure:
            await invoke(client.execs.wait_success, "exec")
        self.assertEqual(failure.exception.exit_code, 7)
        task = await invoke(client.tasks.start, "machine", {"argv": ["/bin/true"]}, intent=_INTENT)
        self.assertEqual(task["operation_id"], "op")
        self.assertEqual((await invoke(client.tasks.wait_success, "task"))["id"], "task")
        self.assertEqual(await invoke(client.tasks.output, "task", "stdout", 1), [(1, b"tsk", 4, False)])
        self.assertEqual(server.requests[-1][2]["wait"], ["true"])
        await invoke(client.tasks.cancel, "task", intent=_INTENT, revision=7)
        self.assertEqual((await invoke(client.files.list, "machine"))[0]["name"], "test")
        upload = await invoke(client.files.upload_bytes, "machine", "/workspace/test", _PAYLOAD, intent=_INTENT)
        self.assertEqual(upload["size"], 10)
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory, "source")
            source.write_bytes(_PAYLOAD)
            self.assertEqual((await invoke(client.files.upload, "machine", "/workspace/test", source, intent=_INTENT))["size"], 10)
        first = await invoke(client.files.download, "machine", "/workspace/test", limit=3)
        second = await invoke(client.files.download, "machine", "/workspace/test", offset=3)
        self.assertEqual(b"".join(first + second), _PAYLOAD)
        self.assertEqual((await invoke(client.snapshots.set_current_version, "base", "snap", intent=_INTENT))["alias_revision"], 4)
        await invoke(client.machines.action, "machine", "stop", intent=_INTENT)
        await invoke(client.machines.delete, "machine", intent=_INTENT)
        writes = [record for record in server.requests if record[0] in {"POST", "PUT", "DELETE"}]
        for _, _, _, headers, _ in writes:
            self.assertEqual(headers["If-Control-Epoch"], _INTENT.epoch)
            self.assertEqual(headers["Idempotency-Key"], _INTENT.key)
        deletion = writes[-1]
        self.assertEqual(deletion[3]["If-Match"], '"7"')
        self.assertEqual(json.loads(deletion[4])["expected_generation"], 4)
        self.assertEqual(writes[2][3]["If-Match"], '"7"')
        self.assertEqual(json.loads(writes[2][4])["expected_generation"], 4)

        self.assertEqual((await invoke(client.wait_operation, "partial"))["effect"], "partial")
        for operation, error in (
            ("partial", OperationPartialError), ("unknown", OperationUnknownError),
            ("cancelled", OperationCancelledError), ("failed", OperationError),
        ):
            with self.assertRaises(error) as failed:
                await invoke(client.operations.wait_success, operation)
            self.assertEqual(failed.exception.operation_id, operation)
            self.assertEqual(failed.exception.children, [{"machine_id": "child"}])
        with self.assertRaises(WaitTimeout) as deadline:
            await invoke(client.operations.wait, "slow", timeout=0.05)
        self.assertEqual(deadline.exception.operation_id, "slow")
        cancelled = await invoke(client.operations.cancel, "pending", revision=7, intent=_INTENT)
        self.assertEqual(cancelled["state"], "cancelled")

        with self.assertRaises(UnknownOutcomeError) as unknown:
            await invoke(client.machines.create, {"name": "lost"}, intent=_INTENT)
        self.assertEqual(unknown.exception.intent, _INTENT)
        self.assertEqual(unknown.exception.method, "POST")
        self.assertEqual(unknown.exception.path, "machines")
        self.assertEqual(sum(body == b'{"name":"lost"}' for _, _, _, _, body in server.requests), 1)
        with self.assertRaises(UnknownOutcomeError) as accepted:
            await invoke(client.machines.create, {"name": "accepted"}, intent=_INTENT, revision=7)
        error = accepted.exception
        self.assertEqual((error.operation_id, error.retry, error.intent, error.revision),
                         ("op-accepted", "poll_operation", _INTENT, '"7"'))
        self.assertEqual(error.location, "/v1/operations/op-accepted")
        self.assertEqual(sum(body == b'{"name":"accepted"}' for _, _, _, _, body in server.requests), 1)
        with self.assertRaises(UnknownOutcomeError) as accepted_exec:
            await invoke(client.execs.start, "machine", {"argv": ["/bin/accepted"]}, intent=_INTENT, revision=7)
        self.assertEqual(accepted_exec.exception.exec_id, "exec-accepted")
        self.assertEqual(accepted_exec.exception.revision, '"7"')
        self.assertEqual(accepted_exec.exception.location, "/v1/execs/exec-accepted")
        with self.assertRaises(UnknownOutcomeError) as untrusted:
            await invoke(client.machines.create, {"name": "untrusted"}, intent=_INTENT)
        self.assertIsNone(untrusted.exception.operation_id)
        self.assertIsNone(untrusted.exception.location)
        self.assertEqual(untrusted.exception.retry, "verify_original_intent")
        events = await invoke(client.event_stream, reconnects=1, retry_delay=0)
        self.assertEqual([(event.id, event.data["state"]) for event in events], [
            ("epoch:1", "queued"), ("epoch:2", "succeeded"),
        ])
        event_requests = [headers.get("Last-Event-ID") for _, path, _, headers, _ in server.requests if path == "/v1/events"]
        self.assertEqual(event_requests, [None, "epoch:1"])
        with self.assertRaises(PlatformError) as expired:
            await invoke(client.event_stream, "stale")
        self.assertEqual(expired.exception.code, "EVENT_CURSOR_EXPIRED")
        self.assertEqual(expired.exception.request_id, "request-410")


class GuestContract(unittest.TestCase):
    def test_agent_session_and_history_mint_separate_capabilities(self):
        minted = []

        def relay(request):
            if request.url.path.endswith("/guest/credential"):
                minted.append(json.loads(request.content))
                return httpx.Response(200, json={"token": "sbg_" + "1" * 43,
                    "expires_at": (datetime.now(timezone.utc) + timedelta(minutes=4)).isoformat()})
            self.assertTrue(request.headers.get("Authorization", "").startswith("Bearer sbg_"))
            if request.url.path.endswith("/agent-runs"):
                self.assertEqual(request.url.params["machine_id"], "child")
                return httpx.Response(200, json={"items": [{"turn_id": "one"}]})
            self.assertTrue(request.url.path.endswith("/agents/session"))
            return httpx.Response(200, json={"session_id": "session"})

        with patch("sandbox_platform.guest.GuestTransport", return_value=httpx.MockTransport(relay)):
            with GuestClient() as client:
                self.assertEqual(client.agents.get("session")["session_id"], "session")
                self.assertEqual(list(client.machines.agents.history("child")), [{"turn_id": "one"}])
        self.assertEqual(minted, [{"action": "agent.session", "session_id": "session"},
                                  {"action": "agent.session", "target_machine_id": "child"}])

    def test_sync(self):
        self.check_relay(GuestClient)

    def test_async(self):
        self.check_relay(AsyncGuestClient)

    def check_relay(self, client_type):
        with tempfile.TemporaryDirectory() as directory:
            address = str(Path(directory, "relay.sock"))

            class TestSocket(socket.socket):
                def __init__(self):
                    super().__init__(socket.AF_UNIX, socket.SOCK_STREAM)

                def connect(self, unused):
                    return super().connect(address)

            with running_server(UnixHTTPServer(address, RelayAPI), guest=True) as server:
                with patch("sandbox_platform._vsock.relay_socket", TestSocket):
                    with patch("sandbox_platform.guest.relay_socket", TestSocket):
                        if client_type is GuestClient:
                            with GuestClient() as automatic, GuestClient("bound") as bound:
                                asyncio.run(self.scenario(automatic, bound, server))
                        else:
                            async def run():
                                async with AsyncGuestClient() as automatic, AsyncGuestClient("bound") as bound:
                                    await self.scenario(automatic, bound, server)
                            asyncio.run(run())

    async def scenario(self, automatic, bound, server):
        self.assertEqual((await invoke(automatic.identity))["execution_epoch"], 8)
        await invoke(bound.machines.get, "machine")
        self.assertEqual(server.minted, [])
        await invoke(automatic.machines.get, "machine")
        await invoke(automatic.machines.get, "machine")
        self.assertEqual(server.minted, [{"action": "machine.read", "target_machine_id": "machine"}])

        selector = tuple(server.minted[0].items())
        token, _ = automatic._credentials[selector]
        automatic._credentials[selector] = (token, datetime.now(timezone.utc) - timedelta(seconds=1))
        await invoke(automatic.machines.get, "machine")
        self.assertEqual(len(server.minted), 2)

        server.reject_next = True
        await invoke(automatic.machines.get, "machine")
        self.assertEqual(len(server.minted), 3)

        server.reject_next = True
        with self.assertRaises(GuestError) as rejected:
            await invoke(automatic.create, "guest-write", intent=_INTENT)
        self.assertEqual(rejected.exception.intent, _INTENT)
        self.assertEqual(rejected.exception.code, "UNAUTHENTICATED")
        self.assertEqual(sum(method == "POST" and path == "/v1/machines" for method, path, *_ in server.requests), 1)
        with self.assertRaises(UnknownOutcomeError) as accepted:
            await invoke(automatic.create, "accepted", intent=_INTENT)
        self.assertEqual(accepted.exception.operation_id, "op-accepted")
        self.assertEqual(accepted.exception.intent, _INTENT)
        self.assertEqual(sum(method == "POST" and path == "/v1/machines" for method, path, *_ in server.requests), 2)
        self.assertEqual((await invoke(automatic.operations.by_intent, "POST", "/v1/machines", _INTENT))["operation_id"], "op")
        self.assertEqual((await invoke(automatic.operations.get, "op"))["operation_id"], "op")
        self.assertTrue((await invoke(automatic.machines.wait_ready, "machine"))["ready"])
        readiness = []
        await invoke(automatic.machines.wait_ready, "machine", on_update=lambda value: readiness.append(value["ready"]))
        self.assertEqual(readiness, [False, True])
        await invoke(automatic.operations.wait, "op")
        self.assertEqual(server.minted[-1], {"operation_id": "op"})
        self.assertEqual((await invoke(automatic.tasks.get, "task", machine_id="machine"))["id"], "task")
        await invoke(automatic.tasks.wait, "updates", machine_id="machine")
        await invoke(automatic.tasks.output, "task", "stdout", 1, machine_id="machine")
        self.assertEqual(server.minted[-1], {"action": "machine.task", "target_machine_id": "machine"})
        lookup = next(record for record in server.requests if record[1] == "/v1/guest/operation")
        self.assertEqual(lookup[2], {"method": ["POST"], "path": ["/v1/machines"]})
        self.assertEqual(lookup[3]["If-Control-Epoch"], _INTENT.epoch)
        self.assertEqual(lookup[3]["Idempotency-Key"], _INTENT.key)
        self.assertIsNone(lookup[3].get("Authorization"))
        header = next(record[3] for record in server.requests if record[1] == "/v1/machines/machine")
        self.assertEqual(header["Authorization"], "Bearer bound")
        await check_held_cancel(self, automatic, server)


if __name__ == "__main__":
    unittest.main()
