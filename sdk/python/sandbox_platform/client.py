"""Authenticated client for the Sandbox Platform management plane."""

from __future__ import annotations

import base64
import hashlib
from contextlib import closing, contextmanager
from threading import Event as ThreadEvent, Thread
from pathlib import Path
from time import monotonic, sleep
from typing import Callable, Iterator
from urllib.parse import urlsplit, urlunsplit
from uuid import uuid4

import httpx

from .types import (
    ExecResult, GuestFileEntry, GuestFileUpload, LifecycleStatus, Machine, MachineMetrics, MemoryForkBackend,
    Operation, RunningLease, Service, Snapshot, SystemMetrics, Task, TaskOutput,
)

from ._wire import (
    Event, EventParser, Mutation, TERMINAL_OPERATIONS, TERMINAL_TASKS, already_observed,
    event_headers, exec_cursor, file_route, http_options, item as _item, mutation_headers,
    next_page, origin, relative, task_chunk, validate_file_slice,
)
from .errors import (
    PlatformError, UnknownOutcomeError, WaitCancelled, WaitTimeout, successful_operation, successful_process,
)
from .guest_self_delete import GuestSelfDeleteIntent
from .resources import register_resources


class Client:
    def __init__(self, url: str, token: str | None = None, *, timeout: float = 90, verify=True,
                 connect_timeout=None, cookies=None, csrf_token: str | None = None):
        self._url = origin(url)
        self._token = token
        self._http = httpx.Client(**http_options(
            url, token, timeout, connect_timeout, verify, cookies=cookies, csrf_token=csrf_token,
        ))
        register_resources(self)

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()

    def close(self):
        self._http.close()

    _relative = staticmethod(relative)

    @staticmethod
    def _check(response: httpx.Response):
        if not response.is_success:
            raise PlatformError(response)
        return response

    def _send_http(self, method, path, *, stream=False, **args):
        if stream:
            request = self._http.build_request(method, path, **args)
            return self._http.send(request, stream=True)
        return self._http.request(method, path, **args)

    def _request(self, method, path, *, stream=False, **args):
        response = self._send_http(method, self._relative(path), stream=stream, **args)
        return response if stream else self._check(response)

    def get(self, path, **params):
        return self._request("GET", path, params=params or None).json()

    def intent(self) -> Mutation:
        return Mutation(self.get("control")["control_epoch"], str(uuid4()))

    def _mutation_request(self, method, path, intent, **args):
        response = None
        try:
            response = self._request(method, path, stream=True, **args)
            response.read()
            self._check(response)
            return response.json() if response.status_code != 204 else None
        except PlatformError as error:
            error.intent, error.method, error.path = intent, method, path
            raise
        except (httpx.ReadError, httpx.WriteError, httpx.ReadTimeout, httpx.WriteTimeout, httpx.RemoteProtocolError) as error:
            raise UnknownOutcomeError(error, method, path, intent, response=response, headers=args.get("headers")) from error
        finally:
            if response is not None:
                response.close()

    def mutate(self, path, body=None, *, method="POST", intent=None, revision=None):
        intent = intent or self.intent()
        return self._mutation_request(
            method, path, intent, json={} if body is None else body, headers=mutation_headers(intent, revision),
        )

    def upload(self, path, source, *, method="PUT", intent=None, revision=None, digest=False):
        """Send a local file as a bounded-length binary request."""
        intent = intent or self.intent()
        headers = mutation_headers(intent, revision)
        with Path(source).open("rb") as file:
            headers["Content-Type"] = "application/octet-stream"
            headers["Content-Length"] = str(file.seek(0, 2))
            file.seek(0)
            if digest:
                hasher = hashlib.sha256()
                for block in iter(lambda: file.read(65536), b""):
                    hasher.update(block)
                headers["X-Content-SHA256"] = hasher.hexdigest()
                file.seek(0)
            return self._mutation_request(
                method, path, intent, content=iter(lambda: file.read(65536), b""), headers=headers
            )

    @contextmanager
    def _stream(self, path, **args):
        with self._http.stream("GET", self._relative(path), **args) as response:
            if not response.is_success:
                response.read()
                self._check(response)
            yield response

    def download(self, path, **params) -> Iterator[bytes]:
        """Yield raw bytes. Closing the iterator releases the response."""
        with self._stream(path, params=params or None) as response:
            yield from response.iter_bytes()

    def guest_self_delete_operation(self, receipt: GuestSelfDeleteIntent) -> Operation:
        """Look up the original Operation using the management account after Guest disconnect."""
        path = _item("machines", receipt.machine_id) + "/guest-self-delete-operation"
        response = self._request("GET", path, headers=mutation_headers(receipt.mutation, None))
        return response.json()

    def get_operation(self, operation_id) -> Operation:
        return self.get(_item("operations", operation_id))

    def _wait_for(self, path, resource, resource_id, terminal, timeout, on_update, cancel_event, **options):
        deadline = monotonic() + timeout

        def remaining_time():
            if cancel_event is not None and cancel_event.is_set():
                raise WaitCancelled(resource, resource_id)
            remaining = deadline - monotonic()
            if remaining <= 0:
                raise WaitTimeout(resource, resource_id)
            return remaining

        while True:
            remaining = remaining_time()
            request_timeout = self._http.timeout
            limits = {
                name: min(remaining, 10, value) if value is not None else min(remaining, 10)
                for name, value in request_timeout.as_dict().items()
            }
            try:
                result = self._request("GET", path, timeout=httpx.Timeout(**limits), **options).json()
            except httpx.TimeoutException as exc:
                try:
                    remaining_time()
                except (WaitTimeout, WaitCancelled) as wait_error:
                    raise wait_error from exc
                raise
            if on_update is not None:
                on_update(result)
            delay = min(0.35, remaining_time())
            if terminal(result):
                return result
            if cancel_event is None:
                sleep(delay)
            else:
                cancel_event.wait(delay)

    def wait_operation(
        self, operation_id, timeout=180, *, on_update: Callable[[Operation], None] | None = None, cancel_event=None,
    ) -> Operation:
        """Observe any terminal state. A cancellation event stops only observation."""
        return self._wait_for(
            _item("operations", operation_id), "operation", operation_id,
            lambda op: op["state"] in TERMINAL_OPERATIONS, timeout, on_update, cancel_event,
        )

    def wait_operation_success(self, operation_id, timeout=180, **options) -> Operation:
        return successful_operation(self.wait_operation(operation_id, timeout, **options))

    def wait(self, operation_id, timeout=180):
        return self.wait_operation(operation_id, timeout)

    def list_operations(self, *, limit=100, **filters):
        return self.pages("operations", limit=limit, **filters)

    def retry_fork_targets(self, operation_id, *, revision=None, intent=None) -> Operation:
        path = _item("operations", operation_id)
        if revision is None:
            revision = self.get(path)["revision"]
        return self.mutate(path + "/retry", revision=revision, intent=intent)

    def cancel_operation(self, operation_id, *, revision=None, intent=None):
        return self.mutate(_item("operations", operation_id) + "/cancel", revision=revision, intent=intent)

    def list_backup_policies(self):
        return self.pages("backups/policies")

    def list_backups(self, *, policy_id=None):
        return self.pages("backups", **({"policy_id": policy_id} if policy_id else {}))

    def get_backup(self, backup_id):
        return self.get(_item("backups", backup_id))

    def run_backup(self, policy_id, *, intent=None):
        return self.mutate(_item("backups/policies", policy_id) + "/runs", intent=intent)

    def pages(self, path, *, limit=100, **filters) -> Iterator[dict]:
        return self._pages(path, limit, filters)

    def _pages(self, path, limit, filters) -> Iterator[dict]:
        cursor, seen = "", set()
        while True:
            page = self._request("GET", path, params={**filters, "limit": limit, "cursor": cursor}).json()
            yield from page["items"]
            cursor = next_page(page, seen)
            if not cursor:
                return

    def read_task_output(self, task_id, stream="stdout", offset=0, *, limit=65536) -> TaskOutput:
        return self.get(_item("tasks", task_id) + "/output", stream=stream, offset=offset, limit=limit)

    def task_output(self, task_id, stream="stdout", offset=0, *, wait=True, **options):
        """Yield (start, bytes, next, gap). A subsequent call resumes from next."""
        while True:
            chunk = self.read_task_output(task_id, stream, offset, **options)
            start, data, nxt, gap = task_chunk(chunk, offset)
            if data or gap or nxt != offset:
                yield (start, data, nxt, gap)
            offset = nxt
            if chunk["complete"] or not wait and not data:
                return
            if not data:
                sleep(0.4)

    def events(self, last_event_id="") -> Iterator[Event]:
        """Stream events. Resume after the last ID and resync state on EVENT_CURSOR_EXPIRED."""
        parser = EventParser(last_event_id)
        with self._stream("events", headers=event_headers(last_event_id)) as response:
            for line in response.iter_lines():
                event = parser.feed(line)
                if event is not None:
                    yield event

    def event_stream(self, last_event_id="", *, reconnects=3, retry_delay=0.35) -> Iterator[Event]:
        """Reconnect from the last delivered event ID on transport error or EOF."""
        cursor = last_event_id
        for attempt in range(reconnects + 1):
            try:
                with closing(self.events(cursor)) as events:
                    for event in events:
                        if already_observed(cursor, event.id):
                            continue
                        cursor = event.id or cursor
                        yield event
            except httpx.TransportError:
                if attempt == reconnects:
                    raise
            if attempt < reconnects:
                sleep(retry_delay)

    def tunnel(self, path, *, protocol="sandbox.tunnel.v1", **options):
        """Connect an authenticated WebSocket with the optional websocket dependency."""
        from websockets.sync.client import connect

        rel = urlsplit(self._relative(path))
        url = urlunsplit(
            ("wss" if self._url.scheme == "https" else "ws", self._url.netloc, "/v1/" + rel.path, rel.query, "")
        )
        return connect(
            url, subprotocols=[protocol], additional_headers={"Authorization": f"Bearer {self._token}"},
            **options
        )

    def create_machine(self, spec, **options):
        """Create from a template. System templates accept a registered runtime and private network selection."""
        return self.mutate("machines", spec, **options)

    def get_machine(self, id) -> Machine:
        return self.get(_item("machines", id))

    def get_machine_metrics(self, machine_id) -> MachineMetrics:
        """Read passive execution-scoped metrics and field availability."""
        return self.get(_item("machines", machine_id) + "/metrics")

    def get_system_metrics(self) -> SystemMetrics:
        """Read metrics for the reported Worker or official runtime scope."""
        return self.get("system/metrics")

    def list_files(self, machine_id, path=None, *, limit=100) -> Iterator[GuestFileEntry]:
        filters = {} if path is None else {"path": path}
        return self._pages(_item("machines", machine_id) + "/files/list", limit, filters)

    def download_file(self, machine_id, path) -> Iterator[bytes]:
        return self.download(file_route(machine_id, path))

    def upload_file(self, machine_id, path, source, *, intent=None, revision=None) -> GuestFileUpload:
        """Upload a local file. Reuse the same intent to look up a lost receipt."""
        return self.upload(file_route(machine_id, path), source, intent=intent, revision=revision)

    def list_services(self, machine_id) -> Iterator[Service]:
        return self.pages(_item("machines", machine_id) + "/services")

    def get_service(self, service_id) -> Service:
        return self.get(_item("services", service_id))

    def list_snapshots(self, machine_id=None) -> Iterator[Snapshot]:
        path = "snapshots" if machine_id is None else _item("machines", machine_id) + "/snapshots"
        return self.pages(path)

    def get_snapshot(self, snapshot_id) -> Snapshot:
        return self.get(_item("snapshots", snapshot_id))

    def get_machine_resources(self, machine_id):
        return self.get(_item("machines", machine_id) + "/resources")

    def configure_resources(self, machine_id, resources, *, revision=None, generation=None, intent=None):
        if revision is None or generation is None:
            current = self.get_machine(machine_id)
            if revision is None:
                revision = current["revision"]
            if generation is None:
                generation = current["binding_generation"]
        return self.mutate(_item("machines", machine_id), {
            "resources": resources, "expected_generation": generation,
        }, method="PATCH", revision=revision, intent=intent)

    def list_private_networks(self, *, limit=100):
        return self.pages("networks", limit=limit)

    def get_machine_network(self, machine_id):
        return self.get(_item("machines", machine_id) + "/network")

    def set_network_defaults(self, *, mode=None, network_id=None, revision=None, intent=None):
        body = {}
        if mode is not None:
            body["default_network_mode"] = mode
        if network_id is not None:
            body["default_network_id"] = network_id
        if not body:
            raise ValueError("provide a network mode or an ID")
        if revision is None:
            revision = self.get("system/settings")["revision"]
        return self.mutate("system/settings", body, method="PATCH", revision=revision, intent=intent)

    def get_lifecycle_status(self, machine_id) -> LifecycleStatus:
        return self.get(_item("machines", machine_id) + "/lifecycle")

    def set_default_lifecycle_policy(self, policy, *, revision=None, intent=None):
        if revision is None:
            revision = self.get("system/settings")["revision"]
        return self.mutate("system/settings", {"default_lifecycle_policy": policy},
                           method="PATCH", revision=revision, intent=intent)

    def update_lifecycle_policy(self, machine_id, policy, *, revision=None, generation=None,
                                policy_revision=None, intent=None):
        machine = self.get_machine(machine_id)
        if policy_revision is None:
            policy_revision = machine["lifecycle_policy"]["desired_revision"]
        return self.mutate(_item("machines", machine_id), {
            "expected_generation": machine["binding_generation"] if generation is None else generation,
            "expected_policy_revision": policy_revision, "lifecycle_policy": policy,
        }, method="PATCH", revision=machine["revision"] if revision is None else revision, intent=intent)

    def apply_default_lifecycle_policy(self, default_policy_revision, machines, **options):
        return self.mutate("lifecycle-policy-applications", {
            "default_policy_revision": default_policy_revision, "machines": list(machines),
        }, **options)

    def list_running_leases(self, machine_id) -> Iterator[RunningLease]:
        return self.pages(_item("machines", machine_id) + "/leases")

    def acquire_running_lease(self, machine_id, reason, ttl_seconds, *, revision=None, intent=None) -> RunningLease:
        if revision is None:
            revision = self.get_machine(machine_id)["revision"]
        return self.mutate(_item("machines", machine_id) + "/leases", {
            "semantics_version": 2, "reason": reason, "ttl_seconds": ttl_seconds,
        }, revision=revision, intent=intent)

    def renew_running_lease(self, lease: RunningLease, ttl_seconds, *, intent=None) -> RunningLease:
        result = self.mutate(_item("leases", lease["lease_id"]), {
            "lease_token": lease["lease_token"], "ttl_seconds": ttl_seconds,
        }, method="PATCH", revision=lease["revision"], intent=intent)
        return {**result, "lease_token": lease["lease_token"]}

    def release_running_lease(self, lease: RunningLease, *, intent=None) -> RunningLease:
        return self.mutate(_item("leases", lease["lease_id"]), {"lease_token": lease["lease_token"]},
                           method="DELETE", revision=lease["revision"], intent=intent)

    @contextmanager
    def activity(self, machine_id, reason, *, ttl_seconds=120):
        """Renew a v2 running lease during the block and release it when the block exits."""
        lease = self.acquire_running_lease(machine_id, reason, ttl_seconds)
        stop = ThreadEvent()
        errors = []

        def renew():
            nonlocal lease
            while not stop.wait(ttl_seconds / 3):
                try:
                    lease = self.renew_running_lease(lease, ttl_seconds)
                except Exception as error:
                    errors.append(error)
                    return

        thread = Thread(target=renew, daemon=True)
        thread.start()
        failed = False
        try:
            yield lease["lease_id"]
        except BaseException:
            failed = True
            raise
        finally:
            stop.set()
            thread.join()
            try:
                self.release_running_lease(lease)
            except Exception as error:
                errors.append(error)
            if errors and not failed:
                raise errors[0]

    def get_private_packet_wake_rule(self, machine_id, source_id, transport, port):
        return self.get(_item("machines", machine_id) + "/network/" + _item("wake-rules", source_id) + f"/{transport}/{port}")

    def set_private_packet_wake_rule(self, machine_id, source_id, transport, port, *, enabled,
                                     rule_revision, generation=None, revision=None, intent=None):
        if generation is None or revision is None:
            current = self.get_machine(machine_id)
            generation = current["binding_generation"] if generation is None else generation
            revision = current["revision"] if revision is None else revision
        path = _item("machines", machine_id) + "/network/" + _item("wake-rules", source_id) + f"/{transport}/{port}"
        return self.mutate(path, {"enabled": enabled, "expected_revision": rule_revision,
                                  "expected_generation": generation}, method="PUT", revision=revision, intent=intent)

    def list_volumes(self, *, limit=100):
        return self.pages("volumes", limit=limit)

    def create_volume(self, spec, **options):
        return self.mutate("volumes", spec, **options)

    def get_volume(self, volume_id):
        return self.get(_item("volumes", volume_id))

    def grow_volume(self, volume_id, capacity_bytes, *, intent=None, revision=None):
        if revision is None:
            revision = self.get_volume(volume_id)["revision"]
        return self.mutate(_item("volumes", volume_id), {"capacity_bytes": capacity_bytes},
                           method="PATCH", revision=revision, intent=intent)

    def delete_volume(self, volume_id, *, intent=None, revision=None):
        if revision is None:
            revision = self.get_volume(volume_id)["revision"]
        return self.mutate(_item("volumes", volume_id), method="DELETE", revision=revision, intent=intent)

    def list_volume_snapshots(self, volume_id, *, limit=100):
        return self.pages(_item("volumes", volume_id) + "/snapshots", limit=limit)

    def create_volume_snapshot(self, volume_id, *, intent=None, revision=None):
        if revision is None:
            revision = self.get_volume(volume_id)["revision"]
        return self.mutate(_item("volumes", volume_id) + "/snapshots", revision=revision, intent=intent)

    def get_volume_snapshot(self, snapshot_id):
        return self.get(_item("volume-snapshots", snapshot_id))

    def delete_volume_snapshot(self, snapshot_id, *, intent=None, revision=None):
        if revision is None:
            revision = self.get_volume_snapshot(snapshot_id)["volume_revision"]
        return self.mutate(_item("volume-snapshots", snapshot_id), method="DELETE", revision=revision, intent=intent)

    def clone_volume_snapshot(self, snapshot_id, name, **options):
        return self.mutate(_item("volume-snapshots", snapshot_id) + "/clones", {"name": name}, **options)

    def list_volume_attachments(self, machine_id, *, limit=100):
        return self.pages(_item("machines", machine_id) + "/volume-attachments", limit=limit)

    def attach_volume(self, machine_id, spec, **options):
        body = dict(spec)
        if "expected_volume_revision" not in body:
            body["expected_volume_revision"] = self.get_volume(body["volume_id"])["revision"]
        return self._machine_mutation(machine_id, "volume-attachments", body, **options)

    def detach_volume(self, attachment_id, *, generation, revision, volume_revision, intent=None):
        return self.mutate(
            _item("volume-attachments", attachment_id),
            {"expected_generation": generation, "expected_volume_revision": volume_revision},
            method="DELETE", revision=revision, intent=intent,
        )

    def list_workers(self, *, limit=100):
        return self.pages("workers", limit=limit)

    def get_worker(self, worker_id):
        return self.get(_item("workers", worker_id))

    def get_placement(self, operation_id):
        return self.get(_item("operations", operation_id) + "/placement")

    def set_worker_mode(self, worker_id, mode, reason, *, revision, intent=None):
        return self.mutate(_item("workers", worker_id) + "/maintenance", {"mode": mode, "reason": reason},
                           method="PATCH", revision=revision, intent=intent)

    def revoke_worker_enrollment(self, worker_id, generation, reason, *, revision, intent=None):
        return self.mutate(_item("workers", worker_id) + "/enrollment/revoke", {"enrollment_generation": generation, "reason": reason},
                           method="POST", revision=revision, intent=intent)

    def list_runtime_profiles(self, *, limit=100):
        return self.pages("runtime-profiles", limit=limit)

    def machine_action(self, id, action, *, intent=None, **fields):
        if action not in {"start", "stop", "pause", "resume", "wake"}:
            raise ValueError("unknown machine action")
        return self._machine_mutation(id, action, fields, intent=intent)

    def _machine_mutation(self, id, suffix, body, *, intent=None, revision=None, generation=None):
        if revision is None or generation is None:
            current = self.get_machine(id)
            revision = current["revision"] if revision is None else revision
            generation = current["binding_generation"] if generation is None else generation
        return self.mutate(
            _item("machines", id) + "/" + suffix,
            {**body, "expected_generation": generation}, revision=revision, intent=intent
        )

    def start_task(self, machine_id, spec, **options):
        return self._machine_mutation(machine_id, "tasks", spec, **options)

    def list_desktop_sessions(self, machine_id, *, limit=100):
        return self.pages(_item("machines", machine_id) + "/desktop-sessions", limit=limit)

    def create_desktop_session(self, machine_id, service_id, *, ttl_seconds=900, **options):
        return self._machine_mutation(machine_id, "desktop-sessions", {
            "service_id": service_id, "ttl_seconds": ttl_seconds,
        }, **options)

    def close_desktop_session(self, session_id, *, intent=None):
        return self.mutate(_item("desktop-sessions", session_id), method="DELETE", intent=intent)

    def desktop_socket(self, session_id, **options):
        return self.tunnel(_item("desktop-sessions", session_id) + "/tunnel", **options)

    def get_task(self, task_id) -> Task:
        return self.get(_item("tasks", task_id))

    def cancel_task(self, task_id, grace_seconds=5, *, intent=None, revision=None):
        if revision is None:
            revision = self.get_machine(self.get_task(task_id)["machine_id"])["revision"]
        return self.mutate(_item("tasks", task_id) + "/cancel", {"grace_seconds": grace_seconds}, revision=revision, intent=intent)

    def capture(self, machine_id, purpose="clone", label="", *, capture_mode=None, managed_automations=False, **options):
        body = {"purpose": purpose, "label": label}
        if capture_mode is not None:
            body["capture_mode"] = capture_mode
        if managed_automations:
            body["managed_automations"] = True
        return self._machine_mutation(machine_id, "snapshots", body, **options)

    def checkpoint(self, machine_id, label="", *, managed_automations=False, **options):
        body = {"label": label, "capture_mode": "vm"}
        if managed_automations:
            body["managed_automations"] = True
        return self._machine_mutation(machine_id, "snapshots", body, **options)

    def fork(self, machine_id, child_name, *, require_independent=False, memory_fork_backend: MemoryForkBackend | None = None, **options):
        if memory_fork_backend and not require_independent:
            raise ValueError("memory_fork_backend requires require_independent=True")
        body = {"child_name": child_name}
        if require_independent:
            body["require_independent"] = True
        if memory_fork_backend is not None:
            body["memory_fork_backend"] = memory_fork_backend
        return self._machine_mutation(machine_id, "forks", body, **options)

    def fork_batch(self, machine_id, children, *, require_independent=True, managed_agent_sessions=False, managed_automations=False, volume_policy=None, admission=None, memory_fork_backend: MemoryForkBackend | None = None, **options):
        """Submit a single capture and keep the ordered child IDs through partial completion."""
        body = {"children": children, "require_independent": require_independent}
        if managed_agent_sessions:
            body["managed_agent_sessions"] = True
        if managed_automations:
            body["managed_automations"] = True
        if memory_fork_backend is not None:
            body["memory_fork_backend"] = memory_fork_backend
        if volume_policy is not None:
            body["volume_policy"] = volume_policy
        if admission is not None:
            body["admission"] = admission
        return self._machine_mutation(machine_id, "fork-batches", body, **options)

    def standby(self, machine_id, *, activity_policy=None, **options):
        body = {} if activity_policy is None else {"activity_policy": activity_policy}
        return self._machine_mutation(machine_id, "standby", body, **options)

    def hibernate(self, machine_id, *, activity_policy=None, **options):
        body = {} if activity_policy is None else {"activity_policy": activity_policy}
        return self._machine_mutation(machine_id, "hibernate", body, **options)

    def clone(self, machine_id, child_name, **options):
        return self._machine_mutation(machine_id, "clones", {"child_name": child_name, "copy_policy": "managed_clean"}, **options)

    def restore(self, snapshot_id, name, *, volume_restore_policy=None, managed_automations=False, **options):
        body = {"snapshot_id": snapshot_id, "name": name}
        if managed_automations:
            body["managed_automations"] = True
        if volume_restore_policy is not None:
            body["volume_restore_policy"] = volume_restore_policy
        return self.mutate("restores", body, **options)

    def rollback_vm(self, machine_id, snapshot_id, *, volume_restore_policy="clone_conflicts", **options):
        return self._machine_mutation(machine_id, "rollback", {
            "snapshot_id": snapshot_id, "volume_restore_policy": volume_restore_policy,
        }, **options)

    def list_tokens(self):
        return self.pages("tokens")

    def issue_token(self, spec, *, intent=None):
        return self.mutate("tokens", spec, intent=intent)

    def revoke_token(self, token_id, revision, *, intent=None):
        return self.mutate(_item("tokens", token_id), method="DELETE", revision=revision, intent=intent)

    def expose(self, machine_id, service, *, intent=None, revision=None):
        if revision is None:
            revision = self.get_machine(machine_id)["revision"]
        return self.mutate(_item("machines", machine_id) + "/services", service, intent=intent, revision=revision)

    def list_machines(self, *, limit=100, **filters):
        return self.pages("machines", limit=limit, **filters)

    def delete_machine(self, machine_id, *, revision=None, generation=None, intent=None):
        if revision is None or generation is None:
            machine = self.get_machine(machine_id)
            revision = machine["revision"] if revision is None else revision
            generation = machine["binding_generation"] if generation is None else generation
        return self.mutate(_item("machines", machine_id), {"expected_generation": generation},
                           method="DELETE", revision=revision, intent=intent)

    def change_power(self, machine_id, action, *, revision=None, generation=None, intent=None, **fields):
        if action not in {"start", "stop", "pause", "resume", "wake"}:
            raise ValueError("unknown machine action")
        return self._machine_mutation(machine_id, action, fields, intent=intent, revision=revision, generation=generation)

    def list_tasks(self, machine_id, *, limit=100):
        return self.pages(_item("machines", machine_id) + "/tasks", limit=limit)

    def wait_task(self, task_id, timeout=180, *, on_update=None, cancel_event=None):
        return self._wait_for(
            _item("tasks", task_id), "task", task_id, lambda task: task["state"] in TERMINAL_TASKS,
            timeout, on_update, cancel_event,
        )

    def wait_task_success(self, task_id, timeout=180, **options):
        return successful_process(self.wait_task(task_id, timeout, **options))

    def start_exec(self, machine_id, spec, *, intent=None, revision=None) -> ExecResult:
        return self.mutate(_item("machines", machine_id) + "/execs", spec, intent=intent, revision=revision)

    def list_execs(self, machine_id, *, limit=100):
        return self.pages(_item("machines", machine_id) + "/execs", limit=limit)

    def get_exec(self, exec_id) -> ExecResult:
        return self.get(_item("execs", exec_id))

    def read_exec_output(self, exec_id, cursor=0, *, limit=65536) -> ExecResult:
        return self.get(_item("execs", exec_id) + "/output", cursor=cursor, limit=limit)

    def exec_output(self, exec_id, cursor=0, *, limit=65536, wait=True):
        """Yield Exec pages, including stream, base64 data, byte cursors and terminal status."""
        while True:
            page = self.read_exec_output(exec_id, cursor, limit=limit)
            nxt = exec_cursor(page, cursor)
            if nxt != cursor or page.get("gap") or page["done"]:
                yield page
            if (page["done"] and nxt >= page["end"]) or (not wait and nxt == cursor):
                return
            if nxt == cursor:
                sleep(0.4)
            cursor = nxt

    def wait_exec(self, exec_id, timeout=180, *, on_update=None, cancel_event=None):
        return self._wait_for(
            _item("execs", exec_id), "exec", exec_id, lambda result: result["done"],
            timeout, on_update, cancel_event,
        )

    def wait_exec_success(self, exec_id, timeout=180, **options):
        return successful_process(self.wait_exec(exec_id, timeout, **options))

    def cancel_exec(self, exec_id):
        path = _item("execs", exec_id)
        return self._mutation_request("DELETE", path, None)

    def exec_stdin(self, exec_id, sequence, data=b"", *, eof=False):
        path = _item("execs", exec_id) + "/stdin"
        body = {"seq": sequence, "data_base64": base64.b64encode(data).decode("ascii"), "eof": eof}
        return self._mutation_request("POST", path, None, json=body)

    def resize_exec(self, exec_id, cols, rows):
        path = _item("execs", exec_id) + "/resize"
        return self._mutation_request("POST", path, None, json={"cols": cols, "rows": rows})

    def download_file_range(self, machine_id, path, *, offset=0, limit=None):
        """Slice this live read in bounded memory. Resume by advancing the byte offset."""
        validate_file_slice(offset, limit)
        if limit == 0:
            return
        with closing(self.download_file(machine_id, path)) as chunks:
            for chunk in chunks:
                if offset >= len(chunk):
                    offset -= len(chunk)
                    continue
                selected = chunk[offset:] if limit is None else chunk[offset:offset + limit]
                offset = 0
                yield selected
                if limit is not None:
                    limit -= len(selected)
                    if limit == 0:
                        return

    def upload_file_bytes(self, machine_id, path, data, *, intent=None, revision=None, digest=False):
        intent = intent or self.intent()
        headers = mutation_headers(intent, revision)
        headers["Content-Type"] = "application/octet-stream"
        if digest:
            headers["X-Content-SHA256"] = hashlib.sha256(data).hexdigest()
        return self._mutation_request("PUT", file_route(machine_id, path), intent, content=data, headers=headers)
