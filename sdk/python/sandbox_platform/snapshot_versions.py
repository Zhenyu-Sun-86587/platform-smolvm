"""Named snapshot versions and immutable closure transfers."""

from __future__ import annotations

from typing import TYPE_CHECKING, Literal, TypedDict
from urllib.parse import quote

from .machine_spec import MachineSpecBuilder

if TYPE_CHECKING:
    from . import Client
    from .async_client import AsyncClient
    from .types import Operation, Snapshot


def _restore_request(selector, snapshot, name, *, volume_restore_policy, managed_automations, isolated, spec):
    body = {selector: snapshot, "name": name}
    if managed_automations:
        body["managed_automations"] = True
    if volume_restore_policy is not None:
        body["volume_restore_policy"] = volume_restore_policy
    if isolated is not None:
        body["isolated"] = isolated
    if spec is not None:
        body["spec"] = spec.build() if isinstance(spec, MachineSpecBuilder) else spec
    return body


class SnapshotVersion(TypedDict):
    name: str
    version: str
    current: bool
    alias_revision: int
    publication: Literal["published", "staged", "revision_conflict"]


class SnapshotTransfer(TypedDict, total=False):
    transfer_attempt_id: str
    snapshot_id: str
    snapshot_revision: int
    direction: Literal["archive", "unarchive"]
    state: Literal["queued", "running", "cancelling", "aborting", "committed", "succeeded", "failed", "cancelled"]
    attempt: int
    bytes_transferred: int
    error_code: str
    updated_at: str


class SnapshotPromotion(TypedDict):
    name: str
    current_snapshot_id: str
    alias_revision: int
    changed: bool


class SnapshotStorage(TypedDict, total=False):
    snapshot_version: SnapshotVersion
    residency: Literal["local", "remote", "both"]
    closure_digest: str
    bundle_digest: str
    reader_id: str
    disk_generations: list[str]
    remote_committed_at: str
    transfer_attempt_id: str


class SnapshotVersions(TypedDict, total=False):
    name: str
    current_snapshot_id: str
    alias_revision: int
    items: list[Snapshot]


class SnapshotVersionsResource:
    def __init__(self, client: Client):
        self._client = client

    def versions(self, name: str) -> SnapshotVersions:
        return self._client.get(_path("snapshot-names", name) + "/versions")

    def set_current_version(self, name: str, version: str, *, intent=None, revision=None) -> SnapshotPromotion:
        if revision is None:
            revision = self.versions(name)["alias_revision"]
        return self._client.mutate(
            _path("snapshot-names", name) + "/current", {"snapshot_version": version}, revision=revision, intent=intent,
        )

    def create(self, machine_id: str, name: str, *, staged=False, purpose="clone", capture_mode="vm", label=None, alias_revision=None, managed_automations=False, **options) -> Operation:
        body = {"name": name, "staged": staged, "purpose": purpose, "capture_mode": capture_mode}
        if label is not None:
            body["label"] = label
        if managed_automations:
            body["managed_automations"] = True
        if alias_revision is not None:
            body["expected_alias_revision"] = alias_revision
        return self._client._machine_mutation(machine_id, "snapshots", body, **options)

    def restore(self, from_snapshot: str, name: str, *, volume_restore_policy=None, managed_automations=False,
                isolated: bool | None = None, spec=None, **options) -> Operation:
        body = _restore_request("from_snapshot", from_snapshot, name, volume_restore_policy=volume_restore_policy,
                                managed_automations=managed_automations, isolated=isolated, spec=spec)
        return self._client.mutate("restores", body, **options)

    def archive(self, snapshot_id: str, **options) -> Operation:
        return self._transfer_snapshot(snapshot_id, "archive", **options)

    def unarchive(self, snapshot_id: str, **options) -> Operation:
        return self._transfer_snapshot(snapshot_id, "unarchive", **options)

    def _transfer_snapshot(self, snapshot_id: str, direction: str, *, intent=None, revision=None) -> Operation:
        if revision is None:
            revision = self._client.get_snapshot(snapshot_id)["revision"]
        return self._client.mutate(_path("snapshots", snapshot_id) + "/" + direction, revision=revision, intent=intent)

    def transfer(self, operation_id: str) -> SnapshotTransfer:
        return self._client.get(_path("operations", operation_id) + "/snapshot-transfer")


def _path(resource: str, ident: str) -> str:
    return f"{resource}/{quote(ident, safe='')}"


class AsyncSnapshotVersionsResource:
    def __init__(self, client: AsyncClient):
        self._client = client

    async def versions(self, name: str) -> SnapshotVersions:
        return await self._client.get(_path("snapshot-names", name) + "/versions")

    async def set_current_version(self, name: str, version: str, *, intent=None, revision=None) -> SnapshotPromotion:
        if revision is None:
            revision = (await self.versions(name))["alias_revision"]
        return await self._client.mutate(
            _path("snapshot-names", name) + "/current", {"snapshot_version": version}, revision=revision, intent=intent,
        )

    async def create(self, machine_id: str, name: str, *, staged=False, purpose="clone", capture_mode="vm",
                     label=None, alias_revision=None, managed_automations=False, **options) -> Operation:
        body = {"name": name, "staged": staged, "purpose": purpose, "capture_mode": capture_mode}
        if label is not None:
            body["label"] = label
        if managed_automations:
            body["managed_automations"] = True
        if alias_revision is not None:
            body["expected_alias_revision"] = alias_revision
        return await self._client._machine_mutation(machine_id, "snapshots", body, **options)

    async def restore(self, from_snapshot: str, name: str, *, volume_restore_policy=None, managed_automations=False,
                      isolated: bool | None = None, spec=None, **options) -> Operation:
        body = _restore_request("from_snapshot", from_snapshot, name, volume_restore_policy=volume_restore_policy,
                                managed_automations=managed_automations, isolated=isolated, spec=spec)
        return await self._client.mutate("restores", body, **options)

    async def archive(self, snapshot_id: str, **options) -> Operation:
        return await self._transfer_snapshot(snapshot_id, "archive", **options)

    async def unarchive(self, snapshot_id: str, **options) -> Operation:
        return await self._transfer_snapshot(snapshot_id, "unarchive", **options)

    async def _transfer_snapshot(self, snapshot_id: str, direction: str, *, intent=None, revision=None) -> Operation:
        if revision is None:
            revision = (await self._client.get_snapshot(snapshot_id))["revision"]
        return await self._client.mutate(_path("snapshots", snapshot_id) + "/" + direction, revision=revision, intent=intent)

    async def transfer(self, operation_id: str) -> SnapshotTransfer:
        return await self._client.get(_path("operations", operation_id) + "/snapshot-transfer")
