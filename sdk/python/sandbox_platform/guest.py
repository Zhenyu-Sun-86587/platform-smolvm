"""Guest-scoped commands over the VM's attested Linux virtio-vsock relay."""

from __future__ import annotations

import asyncio
import os
from contextlib import AsyncExitStack, ExitStack, asynccontextmanager, contextmanager
from datetime import datetime, timedelta, timezone
from http.client import HTTPConnection
from threading import Lock
from types import SimpleNamespace
from urllib.parse import unquote, urlencode, urlsplit

import httpx

from ._vsock import AsyncGuestTransport, GuestTransport, RELAY_HOST, relay_port, relay_socket
from ._wire import Mutation, TERMINAL_TASKS, http_options, item as _item, mutation_headers
from .async_client import AsyncClient
from .client import Client
from .errors import PlatformError
from .files import AsyncFileSystemResource, FileSystemResource
from .guest_local_bridge import (
    AsyncGuestLocalBridgeResource, GuestLocalBridgeResource, BRIDGE_ACTION, BRIDGE_GRANT_HEADER,
    BRIDGE_PATH, BRIDGE_PROOF_ENV, BRIDGE_PROOF_HEADER,
)
from .guest_self_delete import (
    SELF_DELETE_PATH, GuestSelfDeleteIntent, GuestSelfDeleteUnknownError,
    self_delete_outcome_unknown, self_delete_response,
)
from .resources import FILES, TASKS, group
from .types import GuestIdentity, Operation, Task, TaskOutput


_RELAY_ORIGIN = f"http://{RELAY_HOST}"
_ANONYMOUS = {"guest/identity", "guest/credential", "guest/operation"}


class GuestError(PlatformError):
    def __init__(self, status, detail=None):
        response = status
        if not isinstance(response, httpx.Response):
            detail = {"message": f"Guest relay HTTP {status}", **(detail or {})}
            response = httpx.Response(status, json={"error": detail})
        super().__init__(response)


class GuestCredentialTransportError(httpx.RequestError):
    """A scoped credential could not be obtained before sending the original request."""


class _GuestConnection(HTTPConnection):
    def connect(self):
        import socket

        channel = relay_socket()
        try:
            channel.settimeout(self.timeout)
            channel.connect((socket.VMADDR_CID_HOST, self.port))
        except BaseException:
            channel.close()
            raise
        self.sock = channel


def _selector(method, path, target_machine=None):
    parts = [unquote(part) for part in urlsplit(path).path.split("/")]
    resource = parts[0]
    target = parts[1] if len(parts) > 1 else ""
    suffix = parts[2] if len(parts) > 2 else ""
    if resource == "guest" and target == "self-delete" and not suffix and method == "POST":
        return {"action": "machine.delete", "target_machine_id": target_machine}
    if resource == "machines":
        if not target:
            return {"action": "machine.create" if method == "POST" else "machine.list"}
        if (method == "DELETE" and not suffix) or suffix == "stop":
            action = "delete"
        else:
            action = {
                "": "read", "forks": "fork", "fork-batches": "fork", "tasks": "task",
                "exec": "exec", "files": "files",
            }.get(suffix)
        if action:
            return {"action": f"machine.{action}", "target_machine_id": target}
    if resource == "tasks" and target_machine:
        return {"action": "machine.task", "target_machine_id": target_machine}
    if resource == "operations" and target and not suffix:
        return {"operation_id": target}
    if resource == "credential-proxies" and target:
        return {"action": "credential_proxy.use", "target_machine_id": target}
    return {}


def _credential(response):
    payload = response.json()
    token = payload["token"]
    expiry = datetime.fromisoformat(payload["expires_at"].replace("Z", "+00:00"))
    if not token.startswith("sbg_") or len(token) != 47 or expiry.tzinfo is None or expiry <= datetime.now(timezone.utc):
        raise ValueError("Guest relay returned an invalid credential")
    return token, expiry


def _recovery_route(method, path):
    return "guest/operation?" + urlencode({"method": method.upper(), "path": f"/v1/{path}"})


def _exec_payload(command, timeout_seconds, cwd, env, stdin):
    return {
        "command": command,
        "timeout_seconds": timeout_seconds,
        **{key: value for key, value in {"cwd": cwd, "env": env, "stdin": stdin}.items() if value is not None},
    }


def _proxy_route(proxy_id, path):
    route = urlsplit(path)
    if (
        route.scheme or route.netloc or route.fragment or not route.path.startswith("/")
        or any(part in ("", ".", "..") for part in route.path[1:].split("/"))
        or any(char in route.path for char in "%\\")
    ):
        raise ValueError("expected an allowlisted absolute upstream path")
    return _item("credential-proxies", proxy_id) + path


def _proxy_headers(content_type, accept):
    return {key: value for key, value in {"Content-Type": content_type, "Accept": accept}.items() if value}


class _GuestResources:
    def _init_guest(self, token, port):
        self._token = token
        self._port = relay_port(port)
        self._credentials = {}
        self.machines = group(self, {
            "list": "list_machines", "get": "get_machine", "create": "create_machine", "fork": "fork",
            "fork_batch": "fork_batch", "stop": "stop_machine", "delete": "delete_machine",
        })
        self.operations = group(self, {
            "get": "get_operation", "wait": "wait_operation", "wait_success": "wait_operation_success",
            "by_intent": "operation_by_intent",
        })
        self.tasks = self.machines.tasks = group(self, TASKS)
        self.files = self.machines.files = group(self, FILES)
        self.execs = self.machines.execs = SimpleNamespace(run=self.exec)

    @staticmethod
    def _check(response):
        if not response.is_success:
            raise GuestError(response)
        return response

    def _auth_args(self, method, path, args):
        headers = httpx.Headers(args.pop("headers", None))
        target = args.pop("target_machine", None)
        requested_grant = headers.pop(BRIDGE_GRANT_HEADER, None)
        headers.pop(BRIDGE_PROOF_HEADER, None)
        if urlsplit(path).path.startswith(BRIDGE_PATH + "/"):
            if proof := os.environ.get(BRIDGE_PROOF_ENV):
                headers[BRIDGE_PROOF_HEADER] = proof
            if self._token is not None:
                return headers, {}, self._token
            scope = {"action": BRIDGE_ACTION}
            if requested_grant:
                scope["grant_id"] = requested_grant
            return headers, scope, None
        if urlsplit(path).path in _ANONYMOUS:
            return headers, {}, None
        if self._token is not None:
            return headers, {}, self._token
        selector = _selector(method, path, target)
        if not selector and urlsplit(path).path.startswith("tasks/"):
            raise ValueError("automatic Guest Task access requires machine_id")
        return headers, selector, None

    def _cached(self, key):
        token, expiry = self._credentials.get(key, (None, None))
        if expiry is not None and expiry > datetime.now(timezone.utc) + timedelta(seconds=2):
            return token

    def _forget(self, selector, token):
        key = tuple(selector.items())
        cached = self._credentials.get(key)
        if cached is not None and cached[0] == token:
            del self._credentials[key]

    def _remember(self, key, response):
        token, expiry = _credential(self._check(response))
        if len(self._credentials) >= 64:
            self._credentials.clear()
        self._credentials[key] = token, expiry
        return token


class GuestClient(_GuestResources, Client):
    """Use automatic Guest discovery or supply a pre-bound scoped token."""

    def __init__(self, token: str | None = None, *, port: int = 6001, timeout: float = 90, connect_timeout=None):
        self._init_guest(token, port)
        self.fs = self.machines.fs = self.files.v2 = FileSystemResource(self)
        self.local_bridge = GuestLocalBridgeResource(self)
        self._timeout = timeout
        self._credential_lock = Lock()
        self._http = httpx.Client(
            **http_options(_RELAY_ORIGIN, None, timeout, connect_timeout, True),
            transport=GuestTransport(self._port), trust_env=False,
        )

    def _scope_token(self, selector, rejected=None):
        key = tuple(selector.items())
        with self._credential_lock:
            cached = self._cached(key)
            if cached and cached != rejected:
                return cached
            try:
                response = self._http.post("guest/credential", json=selector)
            except httpx.RequestError as error:
                raise GuestCredentialTransportError("Guest relay credential request failed") from error
            return self._remember(key, response)

    def _request(self, method, path, *, stream=False, **args):
        path = self._relative(path)
        headers, selector, token = self._auth_args(method, path, args)
        if selector:
            token = self._scope_token(selector)
        if token:
            headers["Authorization"] = f"Bearer {token}"
        response = self._send_http(method, path, stream=stream, headers=headers, **args)
        if selector and response.status_code == 401:
            if method == "GET":
                response.close()
                token = self._scope_token(selector, rejected=token)
                headers["Authorization"] = f"Bearer {token}"
                response = self._send_http(method, path, stream=stream, headers=headers, **args)
            else:
                with self._credential_lock:
                    self._forget(selector, token)
        return response if stream else self._check(response)

    @contextmanager
    def _stream(self, path, **args):
        path = self._relative(path)
        headers, selector, token = self._auth_args("GET", path, args)
        if selector:
            token = self._scope_token(selector)
        if token:
            headers["Authorization"] = f"Bearer {token}"
        with ExitStack() as stack:
            response = stack.enter_context(self._http.stream("GET", path, headers=headers, **args))
            if selector and response.status_code == 401:
                stack.close()
                token = self._scope_token(selector, rejected=token)
                headers["Authorization"] = f"Bearer {token}"
                response = stack.enter_context(self._http.stream("GET", path, headers=headers, **args))
            if not response.is_success:
                response.read()
                self._check(response)
            yield response

    def identity(self) -> GuestIdentity:
        return self.get("guest/identity")

    def prepare_self_delete(self, *, intent: Mutation | None = None) -> GuestSelfDeleteIntent:
        """Prepare an intent that management can use even if the Guest exits before its reply."""
        identity = self.identity()
        original = intent or self.intent()
        return GuestSelfDeleteIntent(identity["machine_id"], original.epoch, original.key)

    def delete_self(self, *, confirm: bool, receipt: GuestSelfDeleteIntent) -> Operation:
        """Submit once and return the accepted Operation without waiting inside the Guest."""
        if confirm is not True:
            raise ValueError("Guest self-delete requires explicit confirmation")
        response = None
        try:
            response = self._request("POST", SELF_DELETE_PATH, stream=True, target_machine=receipt.machine_id,
                                     headers=mutation_headers(receipt.mutation, None), json={"confirm": True})
            response.read()
            self._check(response)
            return self_delete_response(response, receipt)
        except PlatformError as error:
            if not self_delete_outcome_unknown(error):
                raise
            raise GuestSelfDeleteUnknownError(receipt, error, response) from error
        except (httpx.ReadError, httpx.WriteError, httpx.ReadTimeout, httpx.WriteTimeout,
                httpx.RemoteProtocolError, ValueError) as error:
            if isinstance(error, ValueError) and response is None:
                raise
            raise GuestSelfDeleteUnknownError(receipt, error, response) from error
        finally:
            if response is not None:
                response.close()

    def operation_by_intent(self, method, path, intent):
        """Look up the receipt using the originally submitted method, API path and intent."""
        path = self._relative(path.removeprefix("/v1/"))
        return self._request("GET", _recovery_route(method, path), headers=mutation_headers(intent, None)).json()

    def create(self, name, *, intent=None):
        return self.create_machine({"name": name}, intent=intent)

    def fork(self, machine_id, name, *, revision, generation, intent=None):
        return self._machine_mutation(
            machine_id, "forks", {"child_name": name}, revision=revision, generation=generation, intent=intent,
        )

    def machine(self, machine_id):
        return self.get_machine(machine_id)

    def operation(self, operation_id):
        return self.get_operation(operation_id)

    def stop_machine(self, machine_id, *, revision=None, generation=None, intent=None):
        return self._machine_mutation(machine_id, "stop", {}, revision=revision, generation=generation, intent=intent)

    def exec(self, machine_id, command, *, timeout_seconds=60, cwd=None, env=None, stdin=None):
        path = _item("machines", machine_id) + "/exec"
        return self._mutation_request("POST", path, None, json=_exec_payload(command, timeout_seconds, cwd, env, stdin))

    def get_task(self, task_id, *, machine_id=None) -> Task:
        return self._request("GET", _item("tasks", task_id), target_machine=machine_id).json()

    def cancel_task(self, task_id, grace_seconds=5, *, machine_id=None, intent=None, revision=None):
        if machine_id is None:
            machine_id = self.get_task(task_id)["machine_id"]
        if revision is None:
            revision = self.get_machine(machine_id)["revision"]
        intent = intent or self.intent()
        return self._mutation_request(
            "POST", _item("tasks", task_id) + "/cancel", intent, target_machine=machine_id,
            headers=mutation_headers(intent, revision), json={"grace_seconds": grace_seconds},
        )

    def read_task_output(self, task_id, stream="stdout", offset=0, *, limit=65536, machine_id=None) -> TaskOutput:
        return self._request(
            "GET", _item("tasks", task_id) + "/output", target_machine=machine_id,
            params={"stream": stream, "offset": offset, "limit": limit},
        ).json()

    def wait_task(self, task_id, timeout=180, *, on_update=None, cancel_event=None, machine_id=None):
        return self._wait_for(
            _item("tasks", task_id), "task", task_id, lambda task: task["state"] in TERMINAL_TASKS,
            timeout, on_update, cancel_event, target_machine=machine_id,
        )

    @contextmanager
    def _send(self, method, path, body=None, headers=None):
        connection = _GuestConnection(RELAY_HOST, port=self._port, timeout=self._timeout)
        token = self._token if self._token is not None else self._scope_token(_selector(method, path))
        try:
            connection.request(method, "/v1/" + path, body=body, headers={
                "Authorization": f"Bearer {token}", "Connection": "close", **(headers or {}),
            })
            with connection.getresponse() as response:
                yield response
        finally:
            connection.close()

    def proxy_stream(self, proxy_id, path, *, method="GET", body=None, content_type=None, accept=None):
        """Open a bounded upstream response. Read or iterate it inside the context."""
        return self._send(method, _proxy_route(proxy_id, path), body, _proxy_headers(content_type, accept))


class AsyncGuestClient(_GuestResources, AsyncClient):
    """Non-blocking Guest relay client for asyncio."""

    def __init__(self, token: str | None = None, *, port: int = 6001, timeout: float = 90, connect_timeout=None):
        self._init_guest(token, port)
        self.fs = self.machines.fs = self.files.v2 = AsyncFileSystemResource(self)
        self.local_bridge = AsyncGuestLocalBridgeResource(self)
        self._credential_lock = asyncio.Lock()
        self._http = httpx.AsyncClient(
            **http_options(_RELAY_ORIGIN, None, timeout, connect_timeout, True),
            transport=AsyncGuestTransport(self._port), trust_env=False,
        )

    async def _scope_token(self, selector, rejected=None):
        key = tuple(selector.items())
        async with self._credential_lock:
            cached = self._cached(key)
            if cached and cached != rejected:
                return cached
            try:
                response = await self._http.post("guest/credential", json=selector)
            except httpx.RequestError as error:
                raise GuestCredentialTransportError("Guest relay credential request failed") from error
            return self._remember(key, response)

    async def _request(self, method, path, *, stream=False, **args):
        path = self._relative(path)
        headers, selector, token = self._auth_args(method, path, args)
        if selector:
            token = await self._scope_token(selector)
        if token:
            headers["Authorization"] = f"Bearer {token}"
        response = await self._send_http(method, path, stream=stream, headers=headers, **args)
        if selector and response.status_code == 401:
            if method == "GET":
                await response.aclose()
                token = await self._scope_token(selector, rejected=token)
                headers["Authorization"] = f"Bearer {token}"
                response = await self._send_http(method, path, stream=stream, headers=headers, **args)
            else:
                async with self._credential_lock:
                    self._forget(selector, token)
        return response if stream else self._check(response)

    @asynccontextmanager
    async def _stream(self, path, **args):
        path = self._relative(path)
        headers, selector, token = self._auth_args("GET", path, args)
        if selector:
            token = await self._scope_token(selector)
        if token:
            headers["Authorization"] = f"Bearer {token}"
        async with AsyncExitStack() as stack:
            response = await stack.enter_async_context(self._http.stream("GET", path, headers=headers, **args))
            if selector and response.status_code == 401:
                await stack.aclose()
                token = await self._scope_token(selector, rejected=token)
                headers["Authorization"] = f"Bearer {token}"
                response = await stack.enter_async_context(self._http.stream("GET", path, headers=headers, **args))
            if not response.is_success:
                await response.aread()
                self._check(response)
            yield response

    async def identity(self) -> GuestIdentity:
        return await self.get("guest/identity")

    async def prepare_self_delete(self, *, intent: Mutation | None = None) -> GuestSelfDeleteIntent:
        """Prepare an intent that management can use even if the Guest exits before its reply."""
        identity = await self.identity()
        original = intent or await self.intent()
        return GuestSelfDeleteIntent(identity["machine_id"], original.epoch, original.key)

    async def delete_self(self, *, confirm: bool, receipt: GuestSelfDeleteIntent) -> Operation:
        """Submit once and return the accepted Operation without waiting inside the Guest."""
        if confirm is not True:
            raise ValueError("Guest self-delete requires explicit confirmation")
        response = None
        try:
            response = await self._request("POST", SELF_DELETE_PATH, stream=True, target_machine=receipt.machine_id,
                                     headers=mutation_headers(receipt.mutation, None), json={"confirm": True})
            await response.aread()
            self._check(response)
            return self_delete_response(response, receipt)
        except PlatformError as error:
            if not self_delete_outcome_unknown(error):
                raise
            raise GuestSelfDeleteUnknownError(receipt, error, response) from error
        except (httpx.ReadError, httpx.WriteError, httpx.ReadTimeout, httpx.WriteTimeout,
                httpx.RemoteProtocolError, ValueError) as error:
            if isinstance(error, ValueError) and response is None:
                raise
            raise GuestSelfDeleteUnknownError(receipt, error, response) from error
        finally:
            if response is not None:
                await response.aclose()

    async def operation_by_intent(self, method, path, intent):
        path = self._relative(path.removeprefix("/v1/"))
        response = await self._request("GET", _recovery_route(method, path), headers=mutation_headers(intent, None))
        return response.json()

    async def create(self, name, *, intent=None):
        return await self.create_machine({"name": name}, intent=intent)

    async def fork(self, machine_id, name, *, revision, generation, intent=None):
        return await self._machine_mutation(
            machine_id, "forks", {"child_name": name}, revision=revision, generation=generation, intent=intent,
        )

    async def machine(self, machine_id):
        return await self.get_machine(machine_id)

    async def operation(self, operation_id):
        return await self.get_operation(operation_id)

    async def stop_machine(self, machine_id, *, revision=None, generation=None, intent=None):
        return await self._machine_mutation(
            machine_id, "stop", {}, revision=revision, generation=generation, intent=intent,
        )

    async def exec(self, machine_id, command, *, timeout_seconds=60, cwd=None, env=None, stdin=None):
        path = _item("machines", machine_id) + "/exec"
        return await self._mutation_request(
            "POST", path, None, json=_exec_payload(command, timeout_seconds, cwd, env, stdin),
        )

    async def get_task(self, task_id, *, machine_id=None) -> Task:
        response = await self._request("GET", _item("tasks", task_id), target_machine=machine_id)
        return response.json()

    async def cancel_task(self, task_id, grace_seconds=5, *, machine_id=None, intent=None, revision=None):
        if machine_id is None:
            machine_id = (await self.get_task(task_id))["machine_id"]
        if revision is None:
            revision = (await self.get_machine(machine_id))["revision"]
        intent = intent or await self.intent()
        return await self._mutation_request(
            "POST", _item("tasks", task_id) + "/cancel", intent, target_machine=machine_id,
            headers=mutation_headers(intent, revision), json={"grace_seconds": grace_seconds},
        )

    async def read_task_output(self, task_id, stream="stdout", offset=0, *, limit=65536, machine_id=None) -> TaskOutput:
        response = await self._request(
            "GET", _item("tasks", task_id) + "/output", target_machine=machine_id,
            params={"stream": stream, "offset": offset, "limit": limit},
        )
        return response.json()

    async def wait_task(self, task_id, timeout=180, *, on_update=None, cancel_event=None, machine_id=None):
        return await self._wait_for(
            _item("tasks", task_id), "task", task_id, lambda task: task["state"] in TERMINAL_TASKS,
            timeout, on_update, cancel_event, target_machine=machine_id,
        )

    @asynccontextmanager
    async def proxy_stream(self, proxy_id, path, *, method="GET", body=None, content_type=None, accept=None):
        path = _proxy_route(proxy_id, path)
        selector = _selector(method, path)
        token = self._token if self._token is not None else await self._scope_token(selector)
        headers = {"Authorization": f"Bearer {token}", **_proxy_headers(content_type, accept)}
        async with self._http.stream(method, path, headers=headers, content=body) as response:
            yield response
