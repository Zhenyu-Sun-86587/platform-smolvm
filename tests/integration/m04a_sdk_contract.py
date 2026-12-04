#!/usr/bin/env python3
"""Run the Python and TypeScript SDKs against the same loopback HTTP contract."""

import argparse
import asyncio
from collections import Counter
from contextlib import ExitStack, suppress
from hashlib import sha256
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import subprocess
import tempfile
from threading import Event, Lock, Thread
from time import sleep
from urllib.parse import parse_qs, urlsplit

from sandbox_platform import (
    AsyncClient, Client, Mutation, OperationPartialError, PlatformError, UnknownOutcomeError, WaitCancelled, WaitTimeout,
)


ROOT = Path(__file__).resolve().parents[2]
EPOCH = "fixture-epoch"
BYTES = b"abcdefgh"


def operation(identity, state, effect):
    result = {"operation_id": identity, "state": state, "effect": effect, "revision": 1, "kind": "create",
              "stage": "completed" if state != "queued" else "admitted", "control_epoch": EPOCH}
    if effect == "partial":
        result.update(children=[
            {"ordinal": 0, "machine_id": "first", "binding_id": "binding_1", "state": "succeeded", "attempt": 1},
            {"ordinal": 1, "machine_id": "second", "binding_id": "binding_2", "state": "failed", "attempt": 1},
        ])
    return result


class Fixture(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_args):
        pass

    def respond(self, body, media="application/json", status=200):
        self.send_response(status)
        self.send_header("Content-Type", media)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        with suppress(BrokenPipeError, ConnectionResetError):
            self.wfile.write(body)

    def json(self, value, status=200):
        self.respond(json.dumps(value).encode(), status=status)

    def do_GET(self):
        path = urlsplit(self.path)
        query = parse_qs(path.query)
        if path.path == "/browser":
            self.respond(b"""<!doctype html><script type="module">
import { controlled } from "/tests/integration/m04a_clients.mjs";
let error = null;
try { await controlled(location.origin, "ts-browser"); }
catch (e) { error = e.stack || String(e); }
await fetch("/report", {method: "POST", body: JSON.stringify({error})});
</script>""", "text/html")
            return
        if path.path == "/tests/integration/m04a_clients.mjs" or path.path.startswith("/sdk/typescript/dist/"):
            file = (ROOT / path.path.lstrip("/")).resolve()
            if (file == ROOT / "tests/integration/m04a_clients.mjs" or
                    file.is_relative_to(ROOT / "sdk/typescript/dist")) and file.suffix in (".js", ".mjs") and file.is_file():
                self.respond(file.read_bytes(), "text/javascript")
                return
        if path.path.startswith("/v1/"):
            assert self.headers["Authorization"] in {"Bearer " + name for name in self.server.clients}
        if path.path == "/v1/control":
            self.json({"control_epoch": EPOCH})
        elif path.path == "/v1/machines":
            assert query == {"limit": ["1"]} or query == {"limit": ["1"], "cursor": ["first"]}, query
            first = query.get("cursor") is None
            self.json({"items": [{"machine_id": "first" if first else "second"}],
                       "next_cursor": "first" if first else ""})
        elif path.path == "/v1/machines/first/files":
            assert query == {"path": ["/fixture"]}
            self.respond(BYTES, "application/octet-stream")
        elif path.path == "/v1/system/metrics":
            self.json({"availability": "unavailable", "source": "worker", "scope": "worker",
                       "issues": {"runtime": {"code": "WORKER_SCOPE_AMBIGUOUS", "message": "multiple Workers"}},
                       "platform": {"active_access_holds": 0, "wake_waiters": 0, "operations_by_state": {}}})
        elif path.path == "/v1/credential-accounts/git/github/capabilities":
            self.json({"kind": "git", "provider": "github", "auth_types": ["personal_token"],
                       "guest_login": "native", "browser_login": "configuration_required", "refresh": "reauthenticate",
                       "managed_use": "guest_relay_required", "reason_code": "ACCOUNT_CONFIGURATION_REQUIRED"})
        elif path.path == "/v1/operations/pending/wait":
            assert query == {"until": ["terminal"]}, query
            sleep(0.25)  # Clients must time out while the server holds the wait.
            self.json(operation("pending", "succeeded", "applied"))
        elif path.path == "/v1/operations/partial/wait":
            assert query == {"until": ["terminal"]}, query
            self.json(operation("partial", "succeeded", "partial"))
        elif path.path == "/v1/operations/rejected":
            self.json({"error": {"request_id": "req_fixture", "operation_id": "active",
                                 "code": "OPERATION_IN_PROGRESS", "message": "operation active",
                                 "effect": "none", "retry": "poll_operation"}}, status=409)
        elif path.path == "/v1/events":
            client = self.headers["Authorization"].removeprefix("Bearer ")
            cursor = self.headers.get("Last-Event-ID")
            with self.server.lock:
                self.server.event_cursors[client].append(cursor)
            assert cursor in (None, EPOCH + ":1"), cursor
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Connection", "close")
            self.end_headers()
            self.close_connection = True
            frames = [1] if cursor is None else [1, 2]
            for seq in frames:
                update = json.dumps({"state": "succeeded" if seq == 2 else "observing"})
                payload = f"id: {EPOCH}:{seq}\nevent: operation\ndata: {update}\n\n"
                with suppress(BrokenPipeError, ConnectionResetError):
                    self.wfile.write(payload.encode())
                    self.wfile.flush()
        else:
            self.send_error(404)

    def do_POST(self):
        data = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
        if self.path == "/report":
            self.server.browser_error = data["error"]
            self.server.browser_done.set()
            self.json({})
            return
        assert self.path == "/v1/machines", self.path
        client = self.headers["Authorization"].removeprefix("Bearer ")
        assert client in self.server.clients
        assert self.headers["If-Control-Epoch"] == EPOCH
        assert self.headers["Idempotency-Key"] == client + "-original"
        assert data == {"name": "uncertain"}
        with self.server.lock:
            self.server.submissions[client] += 1
            first = self.server.submissions[client] == 1
        if first:
            # Drop the body after acceptance. This also bypasses transparent browser
            # retries of a pooled connection that closes before sending any headers.
            self.send_response(202)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", "100")
            self.send_header("Location", "/v1/operations/original-" + client)
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(b'{"operation_id":')
            self.wfile.flush()
            self.close_connection = True
            return
        self.json(operation("original-" + client, "queued", "none"), status=202)

    def do_PUT(self):
        assert self.path == "/v1/machines/first/files?path=%2Ffixture", self.path
        client = self.headers["Authorization"].removeprefix("Bearer ")
        assert client in self.server.clients and self.headers["Idempotency-Key"] == client + "-upload"
        assert self.headers["If-Control-Epoch"] == EPOCH and self.headers["If-Match"] == '"3"'
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        assert raw == b"test"
        self.json({"upload_id": "upload-" + client, "state": "uploaded", "size": len(raw),
                   "path": "/fixture", "sha256": sha256(raw).hexdigest()})


def check_partial(error):
    assert error.operation["operation_id"] == "partial"
    assert error.operation["effect"] == "partial" and error.code == "OPERATION_PARTIAL"
    assert [child["machine_id"] for child in error.operation["children"]] == ["first", "second"]


def check_unknown(error, intent):
    assert error.effect == "unknown" and error.intent == intent
    assert error.method.upper() == "POST" and error.path.rstrip("/").endswith("machines")
    operation_id = "original-" + intent.key.removesuffix("-original")
    assert (error.operation_id, error.retry) == (operation_id, "poll_operation")


def check_rejection(error):
    assert error.status == 409 and error.code == "OPERATION_IN_PROGRESS"
    assert (error.request_id, error.operation_id, error.effect, error.retry) == (
        "req_fixture", "active", "none", "poll_operation",
    )


def controlled_sync(origin):
    with Client(origin, "python-sync") as client:
        assert [item["machine_id"] for item in client.machines.list(limit=1)] == ["first", "second"]
        assert client.wait_operation("partial")["effect"] == "partial"
        try:
            client.operations.wait_success("partial")
        except OperationPartialError as error:
            check_partial(error)
        else:
            raise AssertionError("partial operation reported success")
        try:
            client.operations.get("rejected")
        except PlatformError as error:
            check_rejection(error)
        else:
            raise AssertionError("expected the structured rejection")
        try:
            client.operations.wait("pending", timeout=0.1)
        except WaitTimeout:
            pass
        else:
            raise AssertionError("wait exceeded deadline without reporting it")
        stop = Event()
        stop.set()
        try:
            client.operations.wait("pending", cancel_event=stop)
        except WaitCancelled:
            pass
        else:
            raise AssertionError("local cancellation did not stop observing")
        assert b"".join(client.files.download("first", "/fixture", offset=2, limit=3)) == b"cde"
        events = client.event_stream(reconnects=1, retry_delay=0)
        try:
            observed = [next(events) for _ in range(2)]
            assert [event.id for event in observed] == [EPOCH + ":1", EPOCH + ":2"]
            assert observed[-1].data["state"] == "succeeded"
        finally:
            events.close()
        intent = Mutation(EPOCH, "python-sync-original")
        try:
            client.machines.create({"name": "uncertain"}, intent=intent)
        except UnknownOutcomeError as error:
            check_unknown(error, intent)
        else:
            raise AssertionError("lost mutation response reported success")
        assert client.machines.create({"name": "uncertain"}, intent=intent)["operation_id"] == "original-python-sync"


async def controlled_async(origin):
    async with AsyncClient(origin, "python-async") as client:
        assert [item["machine_id"] async for item in client.machines.list(limit=1)] == ["first", "second"]
        assert (await client.wait_operation("partial"))["effect"] == "partial"
        try:
            await client.operations.wait_success("partial")
        except OperationPartialError as error:
            check_partial(error)
        else:
            raise AssertionError("partial operation reported success")
        try:
            await client.operations.get("rejected")
        except PlatformError as error:
            check_rejection(error)
        else:
            raise AssertionError("expected the structured rejection")
        try:
            await client.operations.wait("pending", timeout=0.1)
        except WaitTimeout:
            pass
        else:
            raise AssertionError("wait exceeded deadline without reporting it")
        stop = asyncio.Event()
        stop.set()
        try:
            await client.operations.wait("pending", cancel_event=stop)
        except WaitCancelled:
            pass
        else:
            raise AssertionError("local cancellation did not stop observing")
        assert b"".join([part async for part in client.files.download("first", "/fixture", offset=2, limit=3)]) == b"cde"
        events = client.event_stream(reconnects=1, retry_delay=0)
        try:
            observed = [await anext(events) for _ in range(2)]
            assert [event.id for event in observed] == [EPOCH + ":1", EPOCH + ":2"]
            assert observed[-1].data["state"] == "succeeded"
        finally:
            await events.aclose()
        intent = Mutation(EPOCH, "python-async-original")
        try:
            await client.machines.create({"name": "uncertain"}, intent=intent)
        except UnknownOutcomeError as error:
            check_unknown(error, intent)
        else:
            raise AssertionError("lost mutation response reported success")
        assert (await client.machines.create({"name": "uncertain"}, intent=intent))["operation_id"] == "original-python-async"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--node", default="node")
    parser.add_argument("--chromium", required=True)
    args = parser.parse_args()
    with ThreadingHTTPServer(("127.0.0.1", 0), Fixture) as server, ExitStack() as shutdown:
        server.clients = ("python-sync", "python-async", "ts-node", "ts-browser")
        server.submissions = Counter()
        server.event_cursors = {name: [] for name in server.clients}
        server.lock = Lock()
        server.browser_done = Event()
        worker = Thread(target=server.serve_forever, daemon=True)
        worker.start()
        shutdown.callback(worker.join)
        shutdown.callback(server.shutdown)
        origin = "http://127.0.0.1:" + str(server.server_port)
        controlled_sync(origin)
        print("Python sync loopback contract passed", flush=True)
        asyncio.run(controlled_async(origin))
        print("Python async loopback contract passed", flush=True)
        subprocess.run([args.node, str(ROOT / "tests/integration/m04a_clients.mjs"), "controlled", origin],
                       check=True, timeout=30)
        with tempfile.TemporaryDirectory(prefix="m04a-chromium-") as directory:
            with (Path(directory) / "chromium.log").open("w+") as log:
                browser = subprocess.Popen([args.chromium, "--no-sandbox", "--disable-background-networking",
                                            "--no-proxy-server", "--disable-dev-shm-usage",
                                            "--user-data-dir=" + directory, origin + "/browser"],
                                           stdin=subprocess.DEVNULL, stdout=log, stderr=log)
                try:
                    if not server.browser_done.wait(30):
                        log.seek(0)
                        raise RuntimeError("Browser contract produced no result\n" + log.read()[-3000:])
                    assert server.browser_error is None, server.browser_error
                    print("TypeScript Browser loopback contract passed in Chromium", flush=True)
                finally:
                    browser.terminate()
                    try:
                        browser.wait(5)
                    except subprocess.TimeoutExpired:
                        browser.kill()
                        browser.wait()
        assert server.submissions == Counter(dict.fromkeys(server.clients, 2)), server.submissions
        assert all(cursors == [None, EPOCH + ":1"] for cursors in server.event_cursors.values()), server.event_cursors
        print("Shared fixture confirmed one explicit replay and one resumed stream for each client.", flush=True)


if __name__ == "__main__":
    main()
