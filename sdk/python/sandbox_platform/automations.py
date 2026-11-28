"""Automation Jobs, one-shot Run receipts, logs and delivery status."""

from typing import Literal, TypedDict

from ._wire import item
from .types import TaskOutput

_JOBS = "automations"
_RUNS = "automation-runs"


class AutomationRun(TypedDict, total=False):
    id: str
    machine_id: str
    entry_path: str
    state: str
    job_id: str
    task_id: str
    operation_id: str
    exit_code: int
    error: str
    generation: int
    source_hash: str
    source_device_id: str
    source_binding: Literal["bound", "unbound"]


class AutomationLog(TaskOutput, total=False):
    generation: int
    task_id: str


def _log_query(stream, offset, limit, generation, task_id):
    params = {"stream": stream, "offset": offset, "limit": limit}
    if generation is not None:
        params["generation"] = generation
    if task_id is not None:
        params["task_id"] = task_id
    return params


class AutomationsResource:
    def __init__(self, client):
        self._client = client

    def start(self, machine_id, entry_path, *, args=(), request_id=None, revision=None,
            generation=None, intent=None) -> AutomationRun:
        """Submit a run. The backend defaults request_id to the original idempotency key."""
        body = {"entry_path": entry_path, "args": list(args)}
        if request_id is not None:
            body["request_id"] = request_id
        return self._client._machine_mutation(machine_id, "automations/run", body, revision=revision,
                                                generation=generation, intent=intent)

    def get_run(self, run_id) -> AutomationRun:
        return self._client.get(item(_RUNS, run_id))

    run = get_run

    def by_request(self, machine_id, request_id) -> AutomationRun:
        path = item("machines", machine_id) + "/" + _RUNS + "/by-request"
        return self._client.get(item(path, request_id))

    def wait_run(self, run_id, *, timeout=180, on_update=None, cancel_event=None) -> AutomationRun:
        """Observe a one-shot exit or a background Job registration. Cancellation is local."""
        return self._client._wait_for(
            item(_RUNS, run_id), "automation run", run_id,
            lambda run: run["state"] in {"background", "exited", "failed", "paused"},
            timeout, on_update, cancel_event,
        )

    def list(self, machine_id=None, *, limit=100):
        params = {} if machine_id is None else {"machine_id": machine_id}
        return self._client.pages(_JOBS, limit=limit, **params)

    def get(self, job_id):
        return self._client.get(item(_JOBS, job_id))

    def run_logs(self, run_id, *, stream="stdout", offset=0, limit=65536, generation=None, task_id=None) -> AutomationLog:
        return self._client.get(item(_RUNS, run_id) + "/logs",
                                   **_log_query(stream, offset, limit, generation, task_id))

    def logs(self, job_id, *, stream="stdout", offset=0, limit=65536, generation=None, task_id=None) -> AutomationLog:
        return self._client.get(item(_JOBS, job_id) + "/logs",
                                   **_log_query(stream, offset, limit, generation, task_id))

    def deliveries(self, job_id):
        return (self._client.get(item(_JOBS, job_id) + "/deliveries"))["items"]

    def restart(self, job_id, *, revision=None, intent=None) -> AutomationRun:
        if revision is None:
            job = self.get(job_id)
            revision = (self._client.get_machine(job["machine_id"]))["revision"]
        return self._client.mutate(item(_JOBS, job_id) + "/restart", revision=revision, intent=intent)

    def stop(self, job_id, *, intent=None):
        return self._client.mutate(item(_JOBS, job_id) + "/stop", intent=intent)

    def delete(self, job_id, *, intent=None):
        return self._client.mutate(item(_JOBS, job_id), method="DELETE", intent=intent)

    def description(self, job_id):
        return self._client.get(item(_JOBS, job_id) + "/description")

    def description_summaries(self):
        return (self._client.get("automation-descriptions"))["items"]

    def rename(self, job_id, name, *, intent=None):
        return self._client.mutate(item(_JOBS, job_id) + "/description/name", {"name": name},
                                      method="PUT", intent=intent)


class AsyncAutomationsResource:
    def __init__(self, client):
        self._client = client

    async def start(self, machine_id, entry_path, *, args=(), request_id=None, revision=None,
            generation=None, intent=None) -> AutomationRun:
        """Submit a run. The backend defaults request_id to the original idempotency key."""
        body = {"entry_path": entry_path, "args": list(args)}
        if request_id is not None:
            body["request_id"] = request_id
        return await self._client._machine_mutation(machine_id, "automations/run", body, revision=revision,
                                                generation=generation, intent=intent)

    async def get_run(self, run_id) -> AutomationRun:
        return await self._client.get(item(_RUNS, run_id))

    run = get_run

    async def by_request(self, machine_id, request_id) -> AutomationRun:
        path = item("machines", machine_id) + "/" + _RUNS + "/by-request"
        return await self._client.get(item(path, request_id))

    async def wait_run(self, run_id, *, timeout=180, on_update=None, cancel_event=None) -> AutomationRun:
        """Observe a one-shot exit or a background Job registration. Cancellation is local."""
        return await self._client._wait_for(
            item(_RUNS, run_id), "automation run", run_id,
            lambda run: run["state"] in {"background", "exited", "failed", "paused"},
            timeout, on_update, cancel_event,
        )

    def list(self, machine_id=None, *, limit=100):
        params = {} if machine_id is None else {"machine_id": machine_id}
        return self._client.pages(_JOBS, limit=limit, **params)

    async def get(self, job_id):
        return await self._client.get(item(_JOBS, job_id))

    async def run_logs(self, run_id, *, stream="stdout", offset=0, limit=65536, generation=None, task_id=None) -> AutomationLog:
        return await self._client.get(item(_RUNS, run_id) + "/logs",
                                   **_log_query(stream, offset, limit, generation, task_id))

    async def logs(self, job_id, *, stream="stdout", offset=0, limit=65536, generation=None, task_id=None) -> AutomationLog:
        return await self._client.get(item(_JOBS, job_id) + "/logs",
                                   **_log_query(stream, offset, limit, generation, task_id))

    async def deliveries(self, job_id):
        return (await self._client.get(item(_JOBS, job_id) + "/deliveries"))["items"]

    async def restart(self, job_id, *, revision=None, intent=None) -> AutomationRun:
        if revision is None:
            job = await self.get(job_id)
            revision = (await self._client.get_machine(job["machine_id"]))["revision"]
        return await self._client.mutate(item(_JOBS, job_id) + "/restart", revision=revision, intent=intent)

    async def stop(self, job_id, *, intent=None):
        return await self._client.mutate(item(_JOBS, job_id) + "/stop", intent=intent)

    async def delete(self, job_id, *, intent=None):
        return await self._client.mutate(item(_JOBS, job_id), method="DELETE", intent=intent)

    async def description(self, job_id):
        return await self._client.get(item(_JOBS, job_id) + "/description")

    async def description_summaries(self):
        return (await self._client.get("automation-descriptions"))["items"]

    async def rename(self, job_id, name, *, intent=None):
        return await self._client.mutate(item(_JOBS, job_id) + "/description/name", {"name": name},
                                      method="PUT", intent=intent)
