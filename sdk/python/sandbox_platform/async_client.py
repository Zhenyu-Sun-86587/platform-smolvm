"""Async management client using httpx's non-blocking connection pool."""

from __future__ import annotations

import asyncio
import base64
from contextlib import aclosing, asynccontextmanager
import hashlib
import inspect
from pathlib import Path
from typing import AsyncIterator, Awaitable
from urllib.parse import urlsplit, urlunsplit
from uuid import uuid4

import httpx

from ._wire import (
    Event, EventParser, Mutation, already_observed,
    event_headers, file_route, http_options, item as _item, mutation_headers,
    cancellable, next_page, origin, validate_file_slice,
)
from .errors import (
    PlatformError, UnknownOutcomeError, WaitTimeout, successful_operation, successful_process,
)
from .guest_self_delete import GuestSelfDeleteIntent
from .snapshot_versions import _restore_request
from .resources import Observations, register_resources, system_create_placement
from .types import (
    ExecResult, GuestFileEntry, GuestFileUpload, LifecycleStatus, Machine, MachineMetrics, MemoryForkBackend, Organization,
    Operation, RunningLease, Service, Snapshot, SystemMetrics, Task, TaskOutput,
)


class AsyncClient(Observations[Awaitable[Operation], Awaitable[Machine]]):
    def __init__(self, url: str, token: str | None = None, *, timeout: float = 90, verify=True,
                 connect_timeout=None, cookies=None, csrf_token: str | None = None,
                 organization: str | None = None):
        self._url = origin(url)
        self._token = token
        self._settings = dict(timeout=timeout, verify=verify, connect_timeout=connect_timeout, csrf_token=csrf_token)
        self._http = httpx.AsyncClient(**http_options(
            url, token, timeout, connect_timeout, verify, cookies=cookies, csrf_token=csrf_token,
        ))
        register_resources(self, asynchronous=True)
        if organization is not None:
            self._http.headers["X-Sandbox-Organization"] = organization

    def with_organization(self, organization: str):
        """Return a scoped client without changing the device selection."""
        return type(self)(self._url.geturl(), self._token, cookies=self._http.cookies, organization=organization, **self._settings)

    def list_organizations(self, *, limit: int = 100) -> AsyncIterator[Organization]:
        return self.pages("organizations", limit=limit)

    async def select_organization(self, organization: str):
        response = await self._request("PUT", "organizations/current", json={"organization_id": organization})
        return response.json()

    async def accept_organization_invitation(self, token: str, password: str):
        response = await self._request("POST", "auth/organization-invitations/accept",
            json={"token": token, "password": password})
        return response.json()

    async def set_machine_visibility(self, machine_id: str, visibility: str, **options):
        return await self.mutate(_item("machines", machine_id) + "/visibility",
            {"visibility": visibility}, method="PATCH", **options)

    async def __aenter__(self):
        return self

    async def __aexit__(self, *exc):
        await self.aclose()

    async def aclose(self):
        await self._http.aclose()

    async def close(self):
        await self.aclose()

    async def _send_http(self, method, path, *, stream=False, **args):
        request = self._http.build_request(method, path, **args)
        return await self._http.send(request, stream=stream)

    async def _request(self, method, path, *, stream=False, **args):
        response = await self._send_http(method, self._relative(path), stream=stream, **args)
        return response if stream else self._check(response)

    async def get(self, path, **params):
        return (await self._request("GET", path, params=params or None)).json()

    async def intent(self) -> Mutation:
        return Mutation((await self.get("control"))["control_epoch"], str(uuid4()))

    async def _mutation_request(self, method, path, intent, **args):
        response = None
        try:
            response = await self._request(method, path, stream=True, **args)
            await response.aread()
            self._check(response)
            return response.json() if response.status_code != 204 else None
        except PlatformError as error:
            error.intent, error.method, error.path = intent, method, path
            raise
        except (httpx.ReadError, httpx.WriteError, httpx.ReadTimeout, httpx.WriteTimeout, httpx.RemoteProtocolError) as error:
            raise UnknownOutcomeError(error, method, path, intent, response=response, headers=args.get("headers")) from error
        finally:
            if response is not None:
                await response.aclose()

    async def mutate(self, path, body=None, *, method="POST", intent=None, revision=None):
        intent = intent or await self.intent()
        return await self._mutation_request(
            method, path, intent, json={} if body is None else body, headers=mutation_headers(intent, revision),
        )

    async def guest_self_delete_operation(self, receipt: GuestSelfDeleteIntent) -> Operation:
        """Look up the original Operation using the management account after Guest disconnect."""
        path = _item("machines", receipt.machine_id) + "/guest-self-delete-operation"
        response = await self._request("GET", path, headers=mutation_headers(receipt.mutation, None))
        return response.json()

    async def get_operation(self, operation_id) -> Operation:
        return await self.get(_item("operations", operation_id))

    async def get_machine(self, id) -> Machine:
        return await self.get(_item("machines", id))

    async def wait_operation(self, operation_id, timeout=180, *, on_update=None, cancel_event=None) -> Operation:
        return await super().wait_operation(operation_id, timeout, on_update=on_update, cancel_event=cancel_event)

    async def wait(self, operation_id, timeout=180):
        return await self.wait_operation(operation_id, timeout)

    async def wait_ready(self, machine_id, timeout=180, *, on_update=None, cancel_event=None) -> Machine:
        return await super().wait_ready(machine_id, timeout, on_update=on_update, cancel_event=cancel_event)

    async def wait_task(self, task_id, timeout=180, *, on_update=None, cancel_event=None, **scope):
        return await super().wait_task(task_id, timeout, on_update=on_update, cancel_event=cancel_event, **scope)

    async def wait_exec(self, exec_id, timeout=180, *, on_update=None, cancel_event=None, foreground=False):
        return await super().wait_exec(exec_id, timeout, on_update=on_update, cancel_event=cancel_event,
                                       foreground=foreground)

    async def wait_operation_success(self, operation_id, timeout=180, **options) -> Operation:
        return successful_operation(await self.wait_operation(operation_id, timeout, **options))

    async def retry_fork_targets(self, operation_id, *, revision=None, intent=None) -> Operation:
        path = _item("operations", operation_id)
        if revision is None:
            revision = (await self.get(path))["revision"]
        return await self.mutate(path + "/retry", revision=revision, intent=intent)

    async def cancel_operation(self, operation_id, *, revision=None, intent=None):
        return await self.mutate(_item("operations", operation_id) + "/cancel", revision=revision, intent=intent)

    async def get_backup(self, backup_id):
        return await self.get(_item("backups", backup_id))

    async def run_backup(self, policy_id, *, intent=None):
        return await self.mutate(_item("backups/policies", policy_id) + "/runs", intent=intent)

    def pages(self, path, *, limit=100, **filters) -> AsyncIterator[dict]:
        return self._pages(path, limit, filters)

    async def system_placement(self):
        """Discover the create fields for a System template."""
        return system_create_placement([profile async for profile in self.list_runtime_profiles()])

    async def _output(self, read, cursor, wait, page):
        while True:
            value, cursor, done = page(await read(cursor), cursor, wait)
            if value is not None:
                yield value
            if done:
                return

    async def read_task_output(self, task_id, stream="stdout", offset=0, *, limit=65536, wait=False, **scope) -> TaskOutput:
        response = await self._request("GET", _item("tasks", task_id) + "/output", **self._task_scope(**scope),
                                    params={"stream": stream, "offset": offset, "limit": limit, **({"wait": True} if wait else {})})
        return response.json()

    async def create_machine(self, spec, **options):
        """Create from a template. System templates accept a registered runtime and private network selection."""
        return await self.mutate("machines", spec, **options)

    async def get_machine_metrics(self, machine_id) -> MachineMetrics:
        """Read passive execution-scoped metrics and field availability."""
        return await self.get(_item("machines", machine_id) + "/metrics")

    async def get_system_metrics(self) -> SystemMetrics:
        """Read metrics for the reported Worker or official runtime scope."""
        return await self.get("system/metrics")

    def list_files(self, machine_id, path=None, *, limit=100) -> AsyncIterator[GuestFileEntry]:
        filters = {} if path is None else {"path": path}
        return self._pages(_item("machines", machine_id) + "/files/list", limit, filters)

    def download_file(self, machine_id, path) -> AsyncIterator[bytes]:
        return self.download(file_route(machine_id, path))

    async def upload_file(self, machine_id, path, source, *, intent=None, revision=None) -> GuestFileUpload:
        """Upload a local file. Reuse the same intent to look up a lost receipt."""
        return await self.upload(file_route(machine_id, path), source, intent=intent, revision=revision)

    def list_services(self, machine_id) -> AsyncIterator[Service]:
        return self.pages(_item("machines", machine_id) + "/services")

    async def get_service(self, service_id) -> Service:
        return await self.get(_item("services", service_id))

    def list_snapshots(self, machine_id=None) -> AsyncIterator[Snapshot]:
        path = "snapshots" if machine_id is None else _item("machines", machine_id) + "/snapshots"
        return self.pages(path)

    async def get_snapshot(self, snapshot_id) -> Snapshot:
        return await self.get(_item("snapshots", snapshot_id))

    async def get_machine_resources(self, machine_id):
        return await self.get(_item("machines", machine_id) + "/resources")

    async def configure_resources(self, machine_id, resources, *, revision=None, generation=None, intent=None):
        if revision is None or generation is None:
            current = await self.get_machine(machine_id)
            if revision is None:
                revision = current["revision"]
            if generation is None:
                generation = current["binding_generation"]
        return await self.mutate(_item("machines", machine_id), {
            "resources": resources, "expected_generation": generation,
        }, method="PATCH", revision=revision, intent=intent)

    async def get_machine_network(self, machine_id):
        return await self.get(_item("machines", machine_id) + "/network")

    async def set_network_defaults(self, *, mode=None, network_id=None, revision=None, intent=None):
        body = {}
        if mode is not None:
            body["default_network_mode"] = mode
        if network_id is not None:
            body["default_network_id"] = network_id
        if not body:
            raise ValueError("provide a network mode or an ID")
        if revision is None:
            revision = (await self.get("system/settings"))["revision"]
        return await self.mutate("system/settings", body, method="PATCH", revision=revision, intent=intent)

    async def get_lifecycle_status(self, machine_id) -> LifecycleStatus:
        return await self.get(_item("machines", machine_id) + "/lifecycle")

    async def set_default_lifecycle_policy(self, policy, *, revision=None, intent=None):
        if revision is None:
            revision = (await self.get("system/settings"))["revision"]
        return await self.mutate("system/settings", {"default_lifecycle_policy": policy},
                           method="PATCH", revision=revision, intent=intent)

    async def update_lifecycle_policy(self, machine_id, policy, *, revision=None, generation=None,
                                policy_revision=None, intent=None):
        machine = await self.get_machine(machine_id)
        if policy_revision is None:
            policy_revision = machine["lifecycle_policy"]["desired_revision"]
        return await self.mutate(_item("machines", machine_id), {
            "expected_generation": machine["binding_generation"] if generation is None else generation,
            "expected_policy_revision": policy_revision, "lifecycle_policy": policy,
        }, method="PATCH", revision=machine["revision"] if revision is None else revision, intent=intent)

    async def apply_default_lifecycle_policy(self, default_policy_revision, machines, **options):
        return await self.mutate("lifecycle-policy-applications", {
            "default_policy_revision": default_policy_revision, "machines": list(machines),
        }, **options)

    def list_running_leases(self, machine_id) -> AsyncIterator[RunningLease]:
        return self.pages(_item("machines", machine_id) + "/leases")

    async def acquire_running_lease(self, machine_id, reason, ttl_seconds, *, revision=None, intent=None) -> RunningLease:
        if revision is None:
            revision = (await self.get_machine(machine_id))["revision"]
        return await self.mutate(_item("machines", machine_id) + "/leases", {
            "semantics_version": 2, "reason": reason, "ttl_seconds": ttl_seconds,
        }, revision=revision, intent=intent)

    async def renew_running_lease(self, lease: RunningLease, ttl_seconds, *, intent=None) -> RunningLease:
        result = await self.mutate(_item("leases", lease["lease_id"]), {
            "lease_token": lease["lease_token"], "ttl_seconds": ttl_seconds,
        }, method="PATCH", revision=lease["revision"], intent=intent)
        return {**result, "lease_token": lease["lease_token"]}

    async def release_running_lease(self, lease: RunningLease, *, intent=None) -> RunningLease:
        return await self.mutate(_item("leases", lease["lease_id"]), {"lease_token": lease["lease_token"]},
                           method="DELETE", revision=lease["revision"], intent=intent)

    async def get_private_packet_wake_rule(self, machine_id, source_id, transport, port):
        return await self.get(_item("machines", machine_id) + "/network/" + _item("wake-rules", source_id) + f"/{transport}/{port}")

    async def set_private_packet_wake_rule(self, machine_id, source_id, transport, port, *, enabled,
                                     rule_revision, generation=None, revision=None, intent=None):
        if generation is None or revision is None:
            current = await self.get_machine(machine_id)
            generation = current["binding_generation"] if generation is None else generation
            revision = current["revision"] if revision is None else revision
        path = _item("machines", machine_id) + "/network/" + _item("wake-rules", source_id) + f"/{transport}/{port}"
        return await self.mutate(path, {"enabled": enabled, "expected_revision": rule_revision,
                                  "expected_generation": generation}, method="PUT", revision=revision, intent=intent)

    async def create_volume(self, spec, **options):
        return await self.mutate("volumes", spec, **options)

    async def get_volume(self, volume_id):
        return await self.get(_item("volumes", volume_id))

    async def grow_volume(self, volume_id, capacity_bytes, *, intent=None, revision=None):
        if revision is None:
            revision = (await self.get_volume(volume_id))["revision"]
        return await self.mutate(_item("volumes", volume_id), {"capacity_bytes": capacity_bytes},
                           method="PATCH", revision=revision, intent=intent)

    async def delete_volume(self, volume_id, *, intent=None, revision=None):
        if revision is None:
            revision = (await self.get_volume(volume_id))["revision"]
        return await self.mutate(_item("volumes", volume_id), method="DELETE", revision=revision, intent=intent)

    async def create_volume_snapshot(self, volume_id, *, intent=None, revision=None):
        if revision is None:
            revision = (await self.get_volume(volume_id))["revision"]
        return await self.mutate(_item("volumes", volume_id) + "/snapshots", revision=revision, intent=intent)

    async def get_volume_snapshot(self, snapshot_id):
        return await self.get(_item("volume-snapshots", snapshot_id))

    async def delete_volume_snapshot(self, snapshot_id, *, intent=None, revision=None):
        if revision is None:
            revision = (await self.get_volume_snapshot(snapshot_id))["volume_revision"]
        return await self.mutate(_item("volume-snapshots", snapshot_id), method="DELETE", revision=revision, intent=intent)

    async def clone_volume_snapshot(self, snapshot_id, name, **options):
        return await self.mutate(_item("volume-snapshots", snapshot_id) + "/clones", {"name": name}, **options)

    async def attach_volume(self, machine_id, spec, **options):
        body = dict(spec)
        if "expected_volume_revision" not in body:
            body["expected_volume_revision"] = (await self.get_volume(body["volume_id"]))["revision"]
        return await self._machine_mutation(machine_id, "volume-attachments", body, **options)

    async def detach_volume(self, attachment_id, *, generation, revision, volume_revision, intent=None):
        return await self.mutate(
            _item("volume-attachments", attachment_id),
            {"expected_generation": generation, "expected_volume_revision": volume_revision},
            method="DELETE", revision=revision, intent=intent,
        )

    async def get_worker(self, worker_id):
        return await self.get(_item("workers", worker_id))

    async def get_placement(self, operation_id):
        return await self.get(_item("operations", operation_id) + "/placement")

    async def set_worker_mode(self, worker_id, mode, reason, *, revision, intent=None):
        return await self.mutate(_item("workers", worker_id) + "/maintenance", {"mode": mode, "reason": reason},
                           method="PATCH", revision=revision, intent=intent)

    async def revoke_worker_enrollment(self, worker_id, generation, reason, *, revision, intent=None):
        return await self.mutate(_item("workers", worker_id) + "/enrollment/revoke", {"enrollment_generation": generation, "reason": reason},
                           method="POST", revision=revision, intent=intent)

    async def machine_action(self, id, action, *, intent=None, **fields):
        if action not in {"start", "stop", "pause", "resume", "wake"}:
            raise ValueError("unknown machine action")
        return await self._machine_mutation(id, action, fields, intent=intent)

    async def _machine_mutation(self, id, suffix, body, *, intent=None, revision=None, generation=None):
        if revision is None or generation is None:
            current = await self.get_machine(id)
            revision = current["revision"] if revision is None else revision
            generation = current["binding_generation"] if generation is None else generation
        return await self.mutate(
            _item("machines", id) + "/" + suffix,
            {**body, "expected_generation": generation}, revision=revision, intent=intent
        )

    async def start_task(self, machine_id, spec, **options):
        return await self._machine_mutation(machine_id, "tasks", spec, **options)

    async def create_desktop_session(self, machine_id, service_id, *, ttl_seconds=900, **options):
        return await self._machine_mutation(machine_id, "desktop-sessions", {
            "service_id": service_id, "ttl_seconds": ttl_seconds,
        }, **options)

    async def close_desktop_session(self, session_id, *, intent=None):
        return await self.mutate(_item("desktop-sessions", session_id), method="DELETE", intent=intent)

    async def desktop_socket(self, session_id, *, protocol="sandbox.rfb.v1", **options):
        return await self.tunnel(_item("desktop-sessions", session_id) + "/tunnel", protocol=protocol, **options)

    async def get_task(self, task_id, **scope) -> Task:
        response = await self._request("GET", _item("tasks", task_id), **self._task_scope(**scope))
        return response.json()

    async def cancel_task(self, task_id, grace_seconds=5, *, intent=None, revision=None):
        if revision is None:
            task = await self.get_task(task_id)
            revision = (await self.get_machine(task["machine_id"]))["revision"]
        return await self.mutate(_item("tasks", task_id) + "/cancel", {"grace_seconds": grace_seconds}, revision=revision, intent=intent)

    async def capture(self, machine_id, purpose="clone", label="", *, capture_mode=None, managed_automations=False, **options):
        body = {"purpose": purpose, "label": label}
        if capture_mode is not None:
            body["capture_mode"] = capture_mode
        if managed_automations:
            body["managed_automations"] = True
        return await self._machine_mutation(machine_id, "snapshots", body, **options)

    async def checkpoint(self, machine_id, label="", *, managed_automations=False, **options):
        body = {"label": label, "capture_mode": "vm"}
        if managed_automations:
            body["managed_automations"] = True
        return await self._machine_mutation(machine_id, "snapshots", body, **options)

    async def fork(self, machine_id, child_name, *, require_independent=False, memory_fork_backend: MemoryForkBackend | None = None,
                   isolated: bool | None = None, delete_after=None, visibility: str | None = None, **options):
        if memory_fork_backend and not require_independent:
            raise ValueError("memory_fork_backend requires require_independent=True")
        body = {"child_name": child_name}
        if visibility is not None:
            body["visibility"] = visibility
        if delete_after is not None:
            body["delete_after"] = delete_after
        if isolated is not None:
            body["isolated"] = isolated
        if require_independent:
            body["require_independent"] = True
        if memory_fork_backend is not None:
            body["memory_fork_backend"] = memory_fork_backend
        return await self._machine_mutation(machine_id, "forks", body, **options)

    async def fork_batch(self, machine_id, children, *, require_independent=True, managed_agent_sessions=False,
                         managed_automations=False, volume_policy=None, admission=None,
                         memory_fork_backend: MemoryForkBackend | None = None, isolated: bool | None = None, **options):
        """Submit a single capture and keep the ordered child IDs through partial completion."""
        body = {"children": children, "require_independent": require_independent}
        if isolated is not None:
            body["isolated"] = isolated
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
        return await self._machine_mutation(machine_id, "fork-batches", body, **options)

    async def standby(self, machine_id, *, activity_policy=None, **options):
        body = {} if activity_policy is None else {"activity_policy": activity_policy}
        return await self._machine_mutation(machine_id, "standby", body, **options)

    async def hibernate(self, machine_id, *, activity_policy=None, **options):
        body = {} if activity_policy is None else {"activity_policy": activity_policy}
        return await self._machine_mutation(machine_id, "hibernate", body, **options)

    async def clone(self, machine_id, child_name, **options):
        return await self._machine_mutation(machine_id, "clones", {"child_name": child_name, "copy_policy": "managed_clean"}, **options)

    async def restore(self, snapshot_id, name, *, volume_restore_policy=None, managed_automations=False,
                      isolated: bool | None = None, spec=None, **options):
        body = _restore_request("snapshot_id", snapshot_id, name, volume_restore_policy=volume_restore_policy,
                                managed_automations=managed_automations, isolated=isolated, spec=spec)
        return await self.mutate("restores", body, **options)

    async def rollback_vm(self, machine_id, snapshot_id, *, volume_restore_policy="clone_conflicts", **options):
        return await self._machine_mutation(machine_id, "rollback", {
            "snapshot_id": snapshot_id, "volume_restore_policy": volume_restore_policy,
        }, **options)

    async def issue_token(self, spec, *, intent=None):
        return await self.mutate("tokens", spec, intent=intent)

    async def revoke_token(self, token_id, revision, *, intent=None):
        return await self.mutate(_item("tokens", token_id), method="DELETE", revision=revision, intent=intent)

    async def expose(self, machine_id, service, *, intent=None, revision=None):
        if revision is None:
            revision = (await self.get_machine(machine_id))["revision"]
        return await self.mutate(_item("machines", machine_id) + "/services", service, intent=intent, revision=revision)

    async def delete_machine(self, machine_id, *, revision=None, generation=None, intent=None):
        if revision is None or generation is None:
            machine = await self.get_machine(machine_id)
            revision = machine["revision"] if revision is None else revision
            generation = machine["binding_generation"] if generation is None else generation
        return await self.mutate(_item("machines", machine_id), {"expected_generation": generation},
                           method="DELETE", revision=revision, intent=intent)

    async def change_power(self, machine_id, action, *, revision=None, generation=None, intent=None, **fields):
        if action not in {"start", "stop", "reboot", "pause", "resume", "wake"}:
            raise ValueError("unknown machine action")
        return await self._machine_mutation(machine_id, action, fields, intent=intent, revision=revision, generation=generation)

    async def reboot(self, machine_id, **options):
        return await self.change_power(machine_id, "reboot", **options)

    async def wait_task_success(self, task_id, timeout=180, **options):
        return successful_process(await self.wait_task(task_id, timeout, **options))

    async def start_exec(self, machine_id, spec, *, intent=None, revision=None) -> ExecResult:
        return await self.mutate(_item("machines", machine_id) + "/execs", spec, intent=intent, revision=revision)

    async def run_exec(self, machine_id, spec, *, timeout=180, cancel_event=None, on_update=None,
                       intent=None, revision=None) -> ExecResult:
        """Run a foreground command. Cancelling its observation stops that command."""
        started = await self.start_exec(machine_id, {**spec, "foreground": True, "wait_seconds": 0},
                                     intent=intent, revision=revision)
        if started["done"]:
            return started
        return await self.wait_exec(started["exec_id"], timeout, on_update=on_update,
                               cancel_event=cancel_event, foreground=True)

    async def get_exec(self, exec_id) -> ExecResult:
        return await self.get(_item("execs", exec_id))

    async def read_exec_output(self, exec_id, cursor=0, *, limit=65536, wait=False) -> ExecResult:
        return await self.get(_item("execs", exec_id) + "/output", cursor=cursor, limit=limit, **({"wait": True} if wait else {}))

    async def wait_exec_success(self, exec_id, timeout=180, **options):
        return successful_process(await self.wait_exec(exec_id, timeout, **options))

    async def cancel_exec(self, exec_id):
        path = _item("execs", exec_id)
        return await self._mutation_request("DELETE", path, None)

    async def exec_stdin(self, exec_id, sequence, data=b"", *, eof=False):
        path = _item("execs", exec_id) + "/stdin"
        body = {"seq": sequence, "data_base64": base64.b64encode(data).decode("ascii"), "eof": eof}
        return await self._mutation_request("POST", path, None, json=body)

    async def resize_exec(self, exec_id, cols, rows):
        path = _item("execs", exec_id) + "/resize"
        return await self._mutation_request("POST", path, None, json={"cols": cols, "rows": rows})

    async def upload_file_bytes(self, machine_id, path, data, *, intent=None, revision=None, digest=False):
        intent = intent or await self.intent()
        headers = mutation_headers(intent, revision)
        headers["Content-Type"] = "application/octet-stream"
        if digest:
            headers["X-Content-SHA256"] = hashlib.sha256(data).hexdigest()
        return await self._mutation_request("PUT", file_route(machine_id, path), intent, content=data, headers=headers)

    @asynccontextmanager
    async def _stream(self, path, **args):
        async with aclosing(await self._request("GET", path, stream=True, **args)) as response:
            if not response.is_success:
                await response.aread()
                self._check(response)
            yield response

    async def upload(self, path, source, *, method="PUT", intent=None, revision=None, digest=False):
        """Send a local file using bounded reads from a worker thread."""
        intent = intent or await self.intent()
        headers = mutation_headers(intent, revision)
        # A cancelled disk read can finish in the worker thread. Wait for that read
        # before closing the file so the worker never reads a closed descriptor.
        with Path(source).open("rb") as file:
            headers["Content-Type"] = "application/octet-stream"
            headers["Content-Length"] = str(file.seek(0, 2))
            file.seek(0)

            async def blocks():
                while True:
                    read = asyncio.create_task(asyncio.to_thread(file.read, 65536))
                    try:
                        block = await asyncio.shield(read)
                    except asyncio.CancelledError:
                        await read
                        raise
                    if not block:
                        return
                    yield block

            if digest:
                hasher = hashlib.sha256()
                async for block in blocks():
                    hasher.update(block)
                headers["X-Content-SHA256"] = hasher.hexdigest()
                file.seek(0)
            async with aclosing(blocks()) as content:
                return await self._mutation_request(method, path, intent, content=content, headers=headers)

    async def download(self, path, **params) -> AsyncIterator[bytes]:
        async with self._stream(path, params=params or None) as response:
            async for chunk in response.aiter_bytes():
                yield chunk

    async def _pages(self, path, limit, filters) -> AsyncIterator[dict]:
        cursor, seen = "", set()
        while True:
            response = await self._request("GET", path, params={**filters, "limit": limit, "cursor": cursor})
            page = response.json()
            for item in page["items"]:
                yield item
            cursor = next_page(page, seen)
            if not cursor:
                return

    async def _wait_for(self, path, resource, resource_id, terminal, timeout, on_update, cancel_event,
                        *, change=None, **options):
        async def observe():
            previous = None
            limits = httpx.Timeout(**{key: min(value, 10) if value is not None else 10
                                      for key, value in self._http.timeout.as_dict().items()})
            if change:
                limits.read = None  # The observation deadline covers a held response.
            while True:
                response = await self._request("GET", path, params=change(previous) if change else None,
                                               timeout=limits, **options)
                previous = response.json()
                if on_update is not None:
                    update = on_update(previous)
                    if inspect.isawaitable(update):
                        await update
                if terminal(previous):
                    return previous
                if change is None:
                    await asyncio.sleep(0.35)

        try:
            return await asyncio.wait_for(cancellable(observe(), cancel_event, resource, resource_id), timeout)
        except asyncio.TimeoutError as error:
            raise WaitTimeout(resource, resource_id) from error

    async def events(self, last_event_id="") -> AsyncIterator[Event]:
        parser = EventParser(last_event_id)
        async with self._stream("events", headers=event_headers(last_event_id)) as response:
            async for line in response.aiter_lines():
                event = parser.feed(line)
                if event is not None:
                    yield event

    async def event_stream(self, last_event_id="", *, reconnects=3, retry_delay=0.35) -> AsyncIterator[Event]:
        """Reconnect from the last delivered event ID on transport error or EOF."""
        cursor = last_event_id
        for attempt in range(reconnects + 1):
            try:
                async with aclosing(self.events(cursor)) as events:
                    async for event in events:
                        if already_observed(cursor, event.id):
                            continue
                        cursor = event.id or cursor
                        yield event
            except httpx.TransportError:
                if attempt == reconnects:
                    raise
            if attempt < reconnects:
                await asyncio.sleep(retry_delay)

    async def download_file_range(self, machine_id, path, *, offset=0, limit=None):
        """Slice this live read in bounded memory. Resume by advancing the byte offset."""
        validate_file_slice(offset, limit)
        if limit == 0:
            return
        async with aclosing(self.download_file(machine_id, path)) as chunks:
            async for chunk in chunks:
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

    async def tunnel(self, path, *, protocol="sandbox.tunnel.v1", **options):
        """Connect an authenticated WebSocket with the optional websocket dependency."""
        from websockets.asyncio.client import connect

        rel = urlsplit(self._relative(path))
        url = urlunsplit(
            ("wss" if self._url.scheme == "https" else "ws", self._url.netloc, "/v1/" + rel.path, rel.query, "")
        )
        return await connect(
            url, subprotocols=[protocol], additional_headers={name: self._http.headers[name] for name in ("Authorization", "X-Sandbox-Organization")
                                if name in self._http.headers},
            **options
        )

    @asynccontextmanager
    async def activity(self, machine_id, reason, *, ttl_seconds=120):
        """Renew a v2 running lease during the block and release it on exit."""
        lease = await self.acquire_running_lease(machine_id, reason, ttl_seconds)
        stop = asyncio.Event()
        errors = []

        async def renew():
            nonlocal lease
            while True:
                try:
                    await asyncio.wait_for(stop.wait(), ttl_seconds / 3)
                    return
                except asyncio.TimeoutError:
                    pass
                try:
                    lease = await self.renew_running_lease(lease, ttl_seconds)
                except Exception as error:
                    errors.append(error)
                    return

        task = asyncio.create_task(renew())
        failed = False
        try:
            yield lease["lease_id"]
        except BaseException:
            failed = True
            raise
        finally:
            stop.set()
            await task
            try:
                await self.release_running_lease(lease)
            except Exception as error:
                errors.append(error)
            if errors and not failed:
                raise errors[0]
