"""Installation Environment/Secrets and machine binding and trust state."""

from typing import Literal, TypedDict

from ._wire import item


class EnvironmentRevision(TypedDict):
    catalog: int
    machine: int


class HostBoundTrustStatus(TypedDict, total=False):
    status: Literal["unavailable", "not_configured", "execution_required", "trust_required", "installed"]
    reason_code: str
    machine_revision: int
    execution_epoch: int
    ca_sha256: str


class HostBoundTrustReceipt(TypedDict):
    status: Literal["installed"]
    execution_epoch: int
    ca_sha256: str


def _entry(kind, scope, name):
    return item(item(item("environment", kind), scope), name)


def _machine_environment(machine_id):
    return item("machines", machine_id) + "/environment"


class EnvironmentResource:
    def __init__(self, client):
        self._client = client

    def catalog(self):
        return self._client.get("environment")

    def get_machine(self, machine_id):
        return self._client.get(_machine_environment(machine_id))

    def put_machine(self, machine_id, *, env, bindings, revision, intent=None):
        """Replace the environment and bindings at the machine environment revision."""
        return self._client.mutate(_machine_environment(machine_id), {"env": env, "bindings": bindings},
                                      method="PUT", revision=revision, intent=intent)

    def get_host_bound_trust(self, machine_id) -> HostBoundTrustStatus:
        return self._client.get(_machine_environment(machine_id) + "/host-bound-trust")

    def install_host_bound_trust(self, machine_id, *, revision, execution_epoch, confirm: Literal[True], intent=None) -> HostBoundTrustReceipt:
        if confirm is not True:
            raise ValueError("host-bound CA installation requires confirm=True")
        return self._client.mutate(
            _machine_environment(machine_id) + "/host-bound-trust",
            {"install_ca": True, "expected_execution_epoch": execution_epoch},
            revision=revision, intent=intent,
        )


class AsyncEnvironmentResource:
    def __init__(self, client):
        self._client = client

    async def catalog(self):
        return await self._client.get("environment")

    async def get_machine(self, machine_id):
        return await self._client.get(_machine_environment(machine_id))

    async def put_machine(self, machine_id, *, env, bindings, revision, intent=None):
        """Replace the environment and bindings at the machine environment revision."""
        return await self._client.mutate(_machine_environment(machine_id), {"env": env, "bindings": bindings},
                                      method="PUT", revision=revision, intent=intent)

    async def get_host_bound_trust(self, machine_id) -> HostBoundTrustStatus:
        return await self._client.get(_machine_environment(machine_id) + "/host-bound-trust")

    async def install_host_bound_trust(self, machine_id, *, revision, execution_epoch, confirm: Literal[True], intent=None) -> HostBoundTrustReceipt:
        if confirm is not True:
            raise ValueError("host-bound CA installation requires confirm=True")
        return await self._client.mutate(
            _machine_environment(machine_id) + "/host-bound-trust",
            {"install_ca": True, "expected_execution_epoch": execution_epoch},
            revision=revision, intent=intent,
        )


class EnvironmentEntriesResource:
    def __init__(self, client, kind):
        self._client = client
        self._kind = kind

    def list(self):
        """Return entries of this kind and the original catalog revision."""
        catalog = self._client.get("environment")
        return {**catalog, "items": [entry for entry in catalog["items"] if entry["kind"] == self._kind]}

    def set(self, scope, name, value, *, revision, version=None, domains=None, replace_in=None,
            preserve_host_bound=False, intent=None):
        body = {"value": value}
        if version is not None:
            body["version"] = version
        if domains is not None:
            body["domains"] = list(domains)
        if replace_in is not None:
            body["replace_in"] = list(replace_in)
        if preserve_host_bound:
            body["preserve_host_bound"] = True
        return self._client.mutate(_entry(self._kind, scope, name), body, method="PUT", revision=revision, intent=intent)

    def remove(self, scope, name, *, revision, version=None, intent=None):
        body = {} if version is None else {"version": version}
        return self._client.mutate(_entry(self._kind, scope, name), body, method="DELETE", revision=revision, intent=intent)

    def move(self, scope, name, target_scope, *, revision, version=None, intent=None):
        body = {"scope": target_scope}
        if version is not None:
            body["version"] = version
        return self._client.mutate(_entry(self._kind, scope, name) + "/move", body, revision=revision, intent=intent)


class AsyncEnvironmentEntriesResource:
    def __init__(self, client, kind):
        self._client = client
        self._kind = kind

    async def list(self):
        """Return entries of this kind and the original catalog revision."""
        catalog = await self._client.get("environment")
        return {**catalog, "items": [entry for entry in catalog["items"] if entry["kind"] == self._kind]}

    async def set(self, scope, name, value, *, revision, version=None, domains=None, replace_in=None,
            preserve_host_bound=False, intent=None):
        body = {"value": value}
        if version is not None:
            body["version"] = version
        if domains is not None:
            body["domains"] = list(domains)
        if replace_in is not None:
            body["replace_in"] = list(replace_in)
        if preserve_host_bound:
            body["preserve_host_bound"] = True
        return await self._client.mutate(_entry(self._kind, scope, name), body, method="PUT", revision=revision, intent=intent)

    async def remove(self, scope, name, *, revision, version=None, intent=None):
        body = {} if version is None else {"version": version}
        return await self._client.mutate(_entry(self._kind, scope, name), body, method="DELETE", revision=revision, intent=intent)

    async def move(self, scope, name, target_scope, *, revision, version=None, intent=None):
        body = {"scope": target_scope}
        if version is not None:
            body["version"] = version
        return await self._client.mutate(_entry(self._kind, scope, name) + "/move", body, revision=revision, intent=intent)
