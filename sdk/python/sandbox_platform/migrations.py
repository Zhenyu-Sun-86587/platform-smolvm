"""Fenced cross-Worker migration with the original Operation receipt."""

from typing import Literal, TypedDict

from ._wire import item
from .environment import EnvironmentRevision
from .types import Operation


MigrationMode = Literal["cold", "live"]


class MigrationBootExecution(TypedDict):
    instance_id: str
    incarnation_id: str
    execution_epoch: int


class MigrationBootEnvironmentProof(TypedDict):
    """Acknowledgement of the applied boot environment from the target Guest."""

    revision: EnvironmentRevision
    execution: MigrationBootExecution


class MigrationStatus(TypedDict, total=False):
    migration_id: str
    machine_id: str
    mode: MigrationMode
    source_worker_id: str
    target_worker_id: str
    expected_owner_epoch: int
    target_owner_epoch: int
    phase: str
    state: str
    decision: str
    cancel_requested: bool
    capture_id: str
    manifest_digest: str
    pause_ms: int
    boot_environment: MigrationBootEnvironmentProof
    connections: str
    error: dict


def _migrations(machine_id):
    return item("machines", machine_id) + "/migrations"


class MigrationsResource:
    def __init__(self, client):
        self._client = client

    def start(self, machine_id, target_worker_id, *, mode: MigrationMode = "cold", revision=None, intent=None) -> Operation:
        if revision is None:
            revision = self._client.get_machine(machine_id)["revision"]
        return self._client.mutate(
            _migrations(machine_id), {"mode": mode, "target_worker_id": target_worker_id},
            revision=revision, intent=intent,
        )

    def get(self, machine_id, migration_id) -> MigrationStatus:
        return self._client.get(item(_migrations(machine_id), migration_id))

    def cancel(self, migration_id, *, revision=None, intent=None) -> Operation:
        return self._client.cancel_operation(migration_id, revision=revision, intent=intent)

    def reconcile(self, migration_id, *, revision=None, intent=None) -> Operation:
        return self._client.operations.reconcile(migration_id, revision=revision, intent=intent)


class AsyncMigrationsResource:
    def __init__(self, client):
        self._client = client

    async def start(self, machine_id, target_worker_id, *, mode: MigrationMode = "cold", revision=None, intent=None) -> Operation:
        if revision is None:
            revision = (await self._client.get_machine(machine_id))["revision"]
        return await self._client.mutate(
            _migrations(machine_id), {"mode": mode, "target_worker_id": target_worker_id},
            revision=revision, intent=intent,
        )

    async def get(self, machine_id, migration_id) -> MigrationStatus:
        return await self._client.get(item(_migrations(machine_id), migration_id))

    async def cancel(self, migration_id, *, revision=None, intent=None) -> Operation:
        return await self._client.cancel_operation(migration_id, revision=revision, intent=intent)

    async def reconcile(self, migration_id, *, revision=None, intent=None) -> Operation:
        return await self._client.operations.reconcile(migration_id, revision=revision, intent=intent)
