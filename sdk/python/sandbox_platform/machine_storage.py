"""Machine backup schedules, verified StatePoints, and storage status."""

from __future__ import annotations

from typing import Literal, TypedDict

from ._wire import item


class MachineBackupSchedule(TypedDict, total=False):
    enabled: bool
    revision: int
    interval_seconds: int
    cron: str
    retention_seconds: int
    next_at: str


class MachineBackupDisk(TypedDict):
    device_id: str
    role: str
    volume_id: str
    generation_id: str
    read_only: bool
    capacity_bytes: int


class MachineBackup(TypedDict, total=False):
    backup_id: str
    machine_id: str
    operation_id: str
    kind: Literal["statepoint", "disk"]
    state: str
    trigger: Literal["manual", "schedule"]
    includes_ram: bool
    disks: list[MachineBackupDisk]
    created_at: str
    finished_at: str
    snapshot_id: str
    revision: int
    delete_operation_id: str
    failure: dict[str, str]


class BucketRemoteRef(TypedDict):
    closure_digest: str
    bundle_digest: str
    reader_id: str
    disk_generations: list[str]


class BucketStorageStatus(TypedDict, total=False):
    backend: Literal["file", "bucket"]
    status: str
    bucket_supported: bool
    attempt_id: str
    closure_digest: str
    durability: str
    last_remote_commit: str
    remote_ref: BucketRemoteRef
    unsynced: bool


def _machine(machine_id: str) -> str:
    return item("machines", machine_id)


def _backups(machine_id: str) -> str:
    return _machine(machine_id) + "/backups"


def _schedule(interval_seconds, cron, retention_seconds):
    if (interval_seconds is None) == (cron is None):
        raise ValueError("Provide one interval or UTC cron expression")
    body = {"retention_seconds": retention_seconds}
    if cron is not None:
        body["cron"] = cron
    else:
        body["interval_seconds"] = interval_seconds
    return body


def _storage(backend, sync):
    if (backend is None) == (not sync):
        raise ValueError("Provide one backend or sync=True")
    return {"sync": True} if sync else {"backend": backend}


class MachineBackupsResource:
    def __init__(self, client):
        self._client = client

    def list(self, machine_id: str):
        return self._client.pages(_backups(machine_id))

    def get(self, machine_id: str, backup_id: str) -> MachineBackup:
        return self._client.get(item(_backups(machine_id), backup_id))

    def schedule_get(self, machine_id: str) -> MachineBackupSchedule:
        return self._client.get(_backups(machine_id) + "/schedule")

    def schedule_set(self, machine_id: str, *, retention_seconds: int, interval_seconds=None, cron=None, intent=None) -> MachineBackupSchedule:
        return self._client.mutate(_backups(machine_id) + "/schedule", _schedule(interval_seconds, cron, retention_seconds),
                                   method="PUT", intent=intent)

    def schedule_clear(self, machine_id: str, *, intent=None) -> MachineBackupSchedule:
        return self._client.mutate(_backups(machine_id) + "/schedule", method="DELETE", intent=intent)

    def trigger(self, machine_id: str, *, kind: Literal["statepoint", "disk"] = "statepoint", **options):
        return self._client._machine_mutation(machine_id, "backups", {"kind": kind}, **options)

    def delete(self, machine_id: str, backup_id: str, *, revision=None, intent=None):
        if revision is None:
            revision = self.get(machine_id, backup_id)["revision"]
        return self._client.mutate(item(_backups(machine_id), backup_id), method="DELETE", revision=revision, intent=intent)

    def restore(self, machine_id: str, backup_id: str, *, confirm: Literal[True], **options):
        return self._client._machine_mutation(machine_id, item("backups", backup_id) + "/restore",
                                              {"confirm": confirm}, **options)


class AsyncMachineBackupsResource:
    def __init__(self, client):
        self._client = client

    def list(self, machine_id: str):
        return self._client.pages(_backups(machine_id))

    async def get(self, machine_id: str, backup_id: str) -> MachineBackup:
        return await self._client.get(item(_backups(machine_id), backup_id))

    async def schedule_get(self, machine_id: str) -> MachineBackupSchedule:
        return await self._client.get(_backups(machine_id) + "/schedule")

    async def schedule_set(self, machine_id: str, *, retention_seconds: int, interval_seconds=None, cron=None, intent=None) -> MachineBackupSchedule:
        return await self._client.mutate(_backups(machine_id) + "/schedule", _schedule(interval_seconds, cron, retention_seconds),
                                         method="PUT", intent=intent)

    async def schedule_clear(self, machine_id: str, *, intent=None) -> MachineBackupSchedule:
        return await self._client.mutate(_backups(machine_id) + "/schedule", method="DELETE", intent=intent)

    async def trigger(self, machine_id: str, *, kind: Literal["statepoint", "disk"] = "statepoint", **options):
        return await self._client._machine_mutation(machine_id, "backups", {"kind": kind}, **options)

    async def delete(self, machine_id: str, backup_id: str, *, revision=None, intent=None):
        if revision is None:
            revision = (await self.get(machine_id, backup_id))["revision"]
        return await self._client.mutate(item(_backups(machine_id), backup_id), method="DELETE", revision=revision, intent=intent)

    async def restore(self, machine_id: str, backup_id: str, *, confirm: Literal[True], **options):
        return await self._client._machine_mutation(machine_id, item("backups", backup_id) + "/restore",
                                                    {"confirm": confirm}, **options)


class MachineStorageResource:
    def __init__(self, client):
        self._client = client

    def get(self, machine_id: str) -> BucketStorageStatus:
        return self._client.get(_machine(machine_id) + "/storage")

    def configure(self, machine_id: str, *, backend=None, sync=False, intent=None, revision=None, generation=None):
        body = _storage(backend, sync)
        if revision is None or generation is None:
            current = self._client.get_machine(machine_id)
            revision = current["revision"] if revision is None else revision
            generation = current["binding_generation"] if generation is None else generation
        return self._client.mutate(_machine(machine_id) + "/storage", {**body, "expected_generation": generation},
                                   method="PUT", intent=intent, revision=revision)


class AsyncMachineStorageResource:
    def __init__(self, client):
        self._client = client

    async def get(self, machine_id: str) -> BucketStorageStatus:
        return await self._client.get(_machine(machine_id) + "/storage")

    async def configure(self, machine_id: str, *, backend=None, sync=False, intent=None, revision=None, generation=None):
        body = _storage(backend, sync)
        if revision is None or generation is None:
            current = await self._client.get_machine(machine_id)
            revision = current["revision"] if revision is None else revision
            generation = current["binding_generation"] if generation is None else generation
        return await self._client.mutate(_machine(machine_id) + "/storage", {**body, "expected_generation": generation},
                                         method="PUT", intent=intent, revision=revision)
