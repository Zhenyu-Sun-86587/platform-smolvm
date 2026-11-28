"""Personal account, installation configuration and device SSH key."""

from typing import Literal, TypedDict

from ._wire import Mutation
from .types import SystemMetrics


BootMode = Literal["oci", "system"]
PlacementMode = Literal["auto", "pinned"]


class AccountScope(TypedDict, total=False):
    access: Literal["read", "manage", "tunnel"]
    machine_id: str


class _AccountDevice(TypedDict, total=False):
    device_id: str


class PersonalAccount(_AccountDevice):
    principal_id: str
    username: str
    installation_id: str
    can_link_ssh_key: bool
    scope: AccountScope


class _TemplateVerification(TypedDict, total=False):
    verified_at: str


class AccountTemplate(_TemplateVerification):
    template_id: str
    name: str
    version: int
    image_digest: str
    boot_mode: BootMode
    boot_mode_explicit: bool


class PlacementRejection(TypedDict, total=False):
    worker_id: str
    runtime_instance_id: str
    reason: str


class _WorkerRejections(TypedDict, total=False):
    reason: str
    runtime_rejections: list[PlacementRejection]


class AccountPlacementWorker(_WorkerRejections):
    worker_id: str
    desired_mode: str
    observed_status: str
    ready_system_runtime_ids: list[str]


class AccountRouteDomain(TypedDict):
    route_domain_id: str
    network_id: str
    worker_ids: list[str]


class AccountPlacement(TypedDict):
    default_system_mode: Literal["auto", "explicit_runtime"]
    remote_system_modes: list[PlacementMode]
    local_runtime_ids: list[str]
    runtime_profiles_path: str
    workers: list[AccountPlacementWorker]
    route_domains: list[AccountRouteDomain]


class RegionInventory(AccountPlacement):
    default_zone: str | None


class AccountConfig(TypedDict):
    default_template_id: str | None
    default_zone: str | None
    default_boot_mode: BootMode
    requires_template: bool
    templates: list[AccountTemplate]
    placement: AccountPlacement


class _PreviousKey(TypedDict, total=False):
    replaced_id: str


class AccountSSHKey(_PreviousKey):
    id: str
    device_id: str
    public_key: str
    revision: int


class AccountResource:
    def __init__(self, client):
        self._client = client

    def get(self) -> PersonalAccount:
        return self._client.get("account")

    def config(self) -> AccountConfig:
        return self._client.get("account/config")

    def usage(self) -> SystemMetrics:
        return self._client.get_system_metrics()

    def ssh_key(self) -> AccountSSHKey:
        return self._client.get("account/ssh-key")

    def link_ssh_key(self, public_key: str, *, intent: Mutation | None = None) -> AccountSSHKey:
        return self._client.mutate("account/ssh-key", {"public_key": public_key}, method="PUT", intent=intent)


class AsyncAccountResource:
    def __init__(self, client):
        self._client = client

    async def get(self) -> PersonalAccount:
        return await self._client.get("account")

    async def config(self) -> AccountConfig:
        return await self._client.get("account/config")

    async def usage(self) -> SystemMetrics:
        return await self._client.get_system_metrics()

    async def ssh_key(self) -> AccountSSHKey:
        return await self._client.get("account/ssh-key")

    async def link_ssh_key(self, public_key: str, *, intent: Mutation | None = None) -> AccountSSHKey:
        return await self._client.mutate("account/ssh-key", {"public_key": public_key}, method="PUT", intent=intent)
