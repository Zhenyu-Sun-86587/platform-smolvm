"""Immutable Machine Spec builder and resources for the sync and async clients."""

from dataclasses import dataclass, field
import json

from ._wire import item
from .errors import PlatformError


@dataclass(frozen=True, init=False)
class MachineSpecBuilder:
    """Build creation Specs. Each transformation returns a new builder."""

    _encoded: str = field(repr=False)

    def __init__(self, initial=None):
        spec = {"version": 1, **({} if initial is None else initial)}
        object.__setattr__(self, "_encoded", json.dumps(spec, allow_nan=False))

    def build(self):
        """Return a detached Spec document suitable for API requests."""
        return json.loads(self._encoded)

    def with_base(self, base):
        spec = self.build()
        if "base" in spec and spec["base"] != base:
            raise ValueError("Spec base is already set")
        return MachineSpecBuilder({**spec, "base": base})

    def with_size(self, **size):
        spec = self.build()
        current = spec.get("size", {})
        for field, value in size.items():
            if field in current and current[field] != value:
                raise ValueError(f"Spec size.{field} is already set")
        return MachineSpecBuilder({**spec, "size": {**current, **size}})

    def with_env(self, env):
        return self._with_mapping("env", env)

    def with_secrets(self, secrets):
        return self._with_mapping("secrets", secrets)

    def with_labels(self, labels):
        return self._with_mapping("labels", labels)

    def with_connections(self, connections):
        return self._with_mapping("connections", connections)

    def with_agents(self, *agents):
        spec = self.build()
        return MachineSpecBuilder({**spec, "agents": list(dict.fromkeys([*spec.get("agents", []), *agents]))})

    def _with_mapping(self, key, values):
        spec = self.build()
        return MachineSpecBuilder({**spec, key: {**spec.get(key, {}), **values}})

    def with_networks(self, *networks):
        spec = self.build()
        values = [*spec.get("networks", []), *networks]
        return MachineSpecBuilder({**spec, "networks": list(dict.fromkeys(network.lower() for network in values))})

    def isolated(self, enabled: bool = True):
        return MachineSpecBuilder({**self.build(), "isolated": enabled})

    def with_packages(self, *packages):
        spec = self.build()
        return MachineSpecBuilder({**spec, "packages": list(dict.fromkeys([*spec.get("packages", []), *packages]))})

    def with_delete_after(self, *, seconds=None, cron=None):
        if (seconds is None) == (cron is None):
            raise ValueError("supply either seconds or a UTC cron expression")
        rule = {"seconds": seconds} if seconds is not None else {"cron": cron}
        return MachineSpecBuilder({**self.build(), "delete_after": rule})

    def with_settings(
        self, *, auto_suspend=None, auto_hibernate=None, idle_ignore_outbound=None,
        live_compute_growth=None, memory_fork_profile=None,
    ):
        settings = {
            "auto_suspend": auto_suspend,
            "auto_hibernate": auto_hibernate,
            "idle_ignore_outbound": idle_ignore_outbound,
            "live_compute_growth": live_compute_growth,
            "memory_fork_profile": memory_fork_profile,
        }
        return MachineSpecBuilder({**self.build(), **{key: value for key, value in settings.items() if value is not None}})


def _spec_path(machine_id):
    return item("machines", machine_id) + "/spec"


def _label_path(machine_id):
    return item("machines", machine_id) + "/labels"


def _machine_document(name, spec, **options):
    if isinstance(spec, MachineSpecBuilder):
        spec = spec.build()
    return {"name": name, "spec": spec, **{key: value for key, value in options.items() if value is not None}}


def _expected(revision, hash_value, *, required):
    expected = {}
    if revision is not None:
        expected["expected_revision"] = revision
    if hash_value is not None:
        expected["expected_hash"] = hash_value
    if required and not expected:
        raise ValueError("supply expected_revision or expected_hash from the Spec you reviewed")
    return expected


class MachineSpecsResource:
    def __init__(self, client):
        self._client = client

    def get(self, machine_id):
        return self._client.get(_spec_path(machine_id))

    def create(
        self, name, spec, *, start=None, placement=None, boot_mode=None, runtime_instance_id=None, network=None,
        isolated=None, intent=None,
    ):
        machine = _machine_document(name, spec, start=start, placement=placement, boot_mode=boot_mode,
                                    runtime_instance_id=runtime_instance_id, network=network, isolated=isolated)
        return self._client.mutate("machines", machine, intent=intent)

    def plan(self, machine_id, patch, *, expected_revision=None, expected_hash=None):
        body = {"patch": patch, **_expected(expected_revision, expected_hash, required=False)}
        return self._client._request("POST", _spec_path(machine_id) + "/plan", json=body).json()

    def apply(self, machine_id, patch, *, expected_revision=None, expected_hash=None, intent=None):
        body = {"patch": patch, **_expected(expected_revision, expected_hash, required=True)}
        return self._client.mutate(_spec_path(machine_id), body, method="PATCH", intent=intent)

    def update(self, machine_id, transform):
        """Retry revision conflicts up to three total attempts. Keep transform free of side effects."""
        for attempt in range(3):
            revision = self.get(machine_id)
            patch = transform(revision["current"])
            try:
                return self.apply(machine_id, patch, expected_revision=revision["revision"])
            except PlatformError as error:
                if attempt == 2 or error.code != "REVISION_CONFLICT":
                    raise

    def validate_yaml(self, yaml, *, mode="spec"):
        response = self._client._request(
            "POST", "machine-spec/yaml", params={"mode": mode}, content=yaml, headers={"Content-Type": "application/yaml"},
        )
        return response.json()

    def export_yaml(self, machine_id, *, view="current"):
        return self._client._request("GET", _spec_path(machine_id) + "/yaml", params={"view": view}).text

    def retry_package(self, machine_id, index, *, intent=None):
        return self._client.mutate(_spec_path(machine_id) + "/packages/retry", {"index": index}, intent=intent)

    def get_labels(self, machine_id):
        return self._client.get(_label_path(machine_id))

    def update_labels(self, machine_id, labels, *, expected_revision=None, expected_hash=None, intent=None):
        body = {**labels, **_expected(expected_revision, expected_hash, required=True)}
        return self._client.mutate(_label_path(machine_id), body, method="PATCH", intent=intent)

    def add_labels(self, machine_id, labels, *, expected_revision=None, expected_hash=None, intent=None):
        """Set the supplied labels using a revision or hash from get_labels."""
        return self.update_labels(machine_id, {"set": labels}, expected_revision=expected_revision,
                                  expected_hash=expected_hash, intent=intent)

    def remove_labels(self, machine_id, keys, *, expected_revision=None, expected_hash=None, intent=None):
        """Remove the supplied label keys using a revision or hash from get_labels."""
        return self.update_labels(machine_id, {"remove": keys}, expected_revision=expected_revision,
                                  expected_hash=expected_hash, intent=intent)

    def list_by_labels(self, *selectors, limit=100):
        return self._client.pages("machines", limit=limit, label=list(selectors))

    def list_page_by_labels(self, *selectors, limit=100, cursor=""):
        return self._client.get("machines", label=list(selectors), limit=limit, cursor=cursor)


class AsyncMachineSpecsResource(MachineSpecsResource):
    async def get(self, machine_id):
        return await self._client.get(_spec_path(machine_id))

    async def create(
        self, name, spec, *, start=None, placement=None, boot_mode=None, runtime_instance_id=None, network=None,
        isolated=None, intent=None,
    ):
        machine = _machine_document(name, spec, start=start, placement=placement, boot_mode=boot_mode,
                                    runtime_instance_id=runtime_instance_id, network=network, isolated=isolated)
        return await self._client.mutate("machines", machine, intent=intent)

    async def apply(self, machine_id, patch, *, expected_revision=None, expected_hash=None, intent=None):
        body = {"patch": patch, **_expected(expected_revision, expected_hash, required=True)}
        return await self._client.mutate(_spec_path(machine_id), body, method="PATCH", intent=intent)

    async def plan(self, machine_id, patch, *, expected_revision=None, expected_hash=None):
        body = {"patch": patch, **_expected(expected_revision, expected_hash, required=False)}
        response = await self._client._request("POST", _spec_path(machine_id) + "/plan", json=body)
        return response.json()

    async def update(self, machine_id, transform):
        """Retry revision conflicts up to three total attempts. Keep transform free of side effects."""
        for attempt in range(3):
            revision = await self.get(machine_id)
            patch = transform(revision["current"])
            try:
                return await self.apply(machine_id, patch, expected_revision=revision["revision"])
            except PlatformError as error:
                if attempt == 2 or error.code != "REVISION_CONFLICT":
                    raise

    async def validate_yaml(self, yaml, *, mode="spec"):
        response = await self._client._request(
            "POST", "machine-spec/yaml", params={"mode": mode}, content=yaml, headers={"Content-Type": "application/yaml"},
        )
        return response.json()

    async def export_yaml(self, machine_id, *, view="current"):
        response = await self._client._request("GET", _spec_path(machine_id) + "/yaml", params={"view": view})
        return response.text

    async def retry_package(self, machine_id, index, *, intent=None):
        return await self._client.mutate(_spec_path(machine_id) + "/packages/retry", {"index": index}, intent=intent)

    async def get_labels(self, machine_id):
        return await self._client.get(_label_path(machine_id))

    async def update_labels(self, machine_id, labels, *, expected_revision=None, expected_hash=None, intent=None):
        body = {**labels, **_expected(expected_revision, expected_hash, required=True)}
        return await self._client.mutate(_label_path(machine_id), body, method="PATCH", intent=intent)

    async def list_page_by_labels(self, *selectors, limit=100, cursor=""):
        return await self._client.get("machines", label=list(selectors), limit=limit, cursor=cursor)
