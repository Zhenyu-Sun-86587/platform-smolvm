"""Machine convenience methods that share existing product routes."""

from base64 import b64decode
from contextlib import aclosing, closing
import json
from secrets import randbits
from typing import Literal, TypedDict

from ._wire import item
from .environment import EnvironmentRevision
from .personal_account import RegionInventory
from .types import Operation


_NAME_PREFIXES = ("amber", "bright", "calm", "clear", "quiet", "silver")
_NAME_NOUNS = ("cedar", "cloud", "field", "lake", "pine", "river")
_DIGITS = "0123456789abcdefghijklmnopqrstuvwxyz"


def suggest_name() -> str:
    """Generate a local suggestion using the Web machine-create naming format."""
    adjective = _NAME_PREFIXES[randbits(16) % len(_NAME_PREFIXES)]
    noun = _NAME_NOUNS[randbits(16) % len(_NAME_NOUNS)]
    suffix = randbits(16)
    digits = _DIGITS[suffix % 36]
    while suffix >= 36:
        suffix //= 36
        digits = _DIGITS[suffix % 36] + digits
    return f"{adjective}-{noun}-{digits}"


def _ingress(machine_id):
    return item("machines", machine_id) + "/ingress"


def _desktop(session_id):
    return item("desktop-sessions", session_id)


def _delete_after(seconds, cron):
    if (seconds is None) == (cron is None):
        raise ValueError("supply either seconds or a UTC cron expression")
    return {"seconds": seconds} if seconds is not None else {"cron": cron}


class DesktopAppLaunch(TypedDict, total=False):
    id: str
    environment_revision: EnvironmentRevision


class MachineProductResource:
    def __init__(self, client):
        self._client = client

    def logs(self, machine_id, *, follow=False, incarnation="", after=0):
        """Yield bytes from the machine boot console."""
        path = item("machines", machine_id) + "/console"
        if follow:
            response = self._client._request("GET", path, stream=True, timeout=None, params={
                "incarnation": incarnation, "after": after, "follow": "true",
            })
            with closing(response):
                if response.is_error:
                    response.read()
                    self._client._check(response)
                for line in response.iter_lines():
                    if data := json.loads(line).get("data"):
                        yield b64decode(data)
            return
        while True:
            page = self._client.get(path, incarnation=incarnation, after=after)
            if data := page.get("data"):
                yield b64decode(data)
            if not page["more"]:
                return
            incarnation, after = page["incarnation"], page["next"]

    def suggest_available_name(self):
        return self._client.get("machines/suggest-name")["name"]

    def rename(self, machine_id, name, *, revision=None, generation=None, intent=None) -> Operation:
        if revision is None or generation is None:
            current = self._client.get_machine(machine_id)
            revision = current["revision"] if revision is None else revision
            generation = current["binding_generation"] if generation is None else generation
        return self._client.mutate(item("machines", machine_id), {"name": name, "expected_generation": generation},
                                      method="PATCH", revision=revision, intent=intent)

    def set_auto_suspend_timeout(self, machine_id, seconds, **options) -> Operation:
        """Set the idle Standby timeout. Zero disables automatic Standby."""
        return self._client.update_lifecycle_policy(
            machine_id, {"auto_standby": seconds != 0, "standby_after_seconds": seconds}, **options,
        )

    def set_auto_hibernate_timeout(self, machine_id, seconds, **options) -> Operation:
        """Set the idle Hibernate timeout. Zero disables automatic Hibernate."""
        return self._client.update_lifecycle_policy(
            machine_id, {"auto_hibernate": seconds != 0, "hibernate_after_seconds": seconds}, **options,
        )

    def set_idle_ignore_outbound(self, machine_id, ignore, **options) -> Operation:
        return self._client.update_lifecycle_policy(
            machine_id, {"activity": {"protect_outbound_connections": not ignore}}, **options,
        )

    def set_delete_after(self, machine_id, *, seconds=None, cron=None, expected_revision=None,
                         expected_hash=None, intent=None):
        """Replace the deadline. Zero seconds clears it."""
        body = {"delete_after": _delete_after(seconds, cron)}
        if expected_revision is None and expected_hash is None:
            expected_revision = (self._client.machines.spec.get(machine_id))["revision"]
        return self._client.machines.spec.apply(machine_id, body, expected_revision=expected_revision,
                                                  expected_hash=expected_hash, intent=intent)

    def reconcile_operation(self, operation_id, *, revision=None, intent=None) -> Operation:
        return self._client.mutate(item("operations", operation_id) + "/reconcile",
                                      revision=revision, intent=intent)

    def list_checkpoints(self, machine_id):
        """List VM StatePoints for this machine using the existing snapshot cursor."""
        for snapshot in self._client.list_snapshots(machine_id):
            if snapshot.get("capture_mode") == "vm":
                yield snapshot

    def delete_snapshot(self, snapshot_id, *, revision=None, intent=None) -> Operation:
        if revision is None:
            revision = (self._client.get_snapshot(snapshot_id))["revision"]
        return self._client.mutate(item("snapshots", snapshot_id), method="DELETE", revision=revision, intent=intent)

    def verify_snapshot(self, snapshot_id, *, verification: Literal["checksum", "restore"] = "checksum",
                            revision=None, intent=None) -> Operation:
        if revision is None:
            revision = (self._client.get_snapshot(snapshot_id))["revision"]
        return self._client.mutate(item("snapshots", snapshot_id) + "/verify", {"verification": verification},
                                       revision=revision, intent=intent)

    def regions(self) -> RegionInventory:
        """Report observed placement and configured route domains from the installation."""
        config = self._client.account.config()
        return {**config["placement"], "default_zone": config["default_zone"]}


class AsyncMachineProductResource:
    def __init__(self, client):
        self._client = client

    async def logs(self, machine_id, *, follow=False, incarnation="", after=0):
        """Yield bytes from the machine boot console."""
        path = item("machines", machine_id) + "/console"
        if follow:
            response = await self._client._request("GET", path, stream=True, timeout=None, params={
                "incarnation": incarnation, "after": after, "follow": "true",
            })
            async with aclosing(response):
                if response.is_error:
                    await response.aread()
                    self._client._check(response)
                async for line in response.aiter_lines():
                    if data := json.loads(line).get("data"):
                        yield b64decode(data)
            return
        while True:
            page = await self._client.get(path, incarnation=incarnation, after=after)
            if data := page.get("data"):
                yield b64decode(data)
            if not page["more"]:
                return
            incarnation, after = page["incarnation"], page["next"]

    async def suggest_available_name(self):
        return (await self._client.get("machines/suggest-name"))["name"]

    async def rename(self, machine_id, name, *, revision=None, generation=None, intent=None) -> Operation:
        if revision is None or generation is None:
            current = await self._client.get_machine(machine_id)
            revision = current["revision"] if revision is None else revision
            generation = current["binding_generation"] if generation is None else generation
        return await self._client.mutate(item("machines", machine_id), {"name": name, "expected_generation": generation},
                                      method="PATCH", revision=revision, intent=intent)

    async def set_auto_suspend_timeout(self, machine_id, seconds, **options) -> Operation:
        """Set the idle Standby timeout. Zero disables automatic Standby."""
        return await self._client.update_lifecycle_policy(
            machine_id, {"auto_standby": seconds != 0, "standby_after_seconds": seconds}, **options,
        )

    async def set_auto_hibernate_timeout(self, machine_id, seconds, **options) -> Operation:
        """Set the idle Hibernate timeout. Zero disables automatic Hibernate."""
        return await self._client.update_lifecycle_policy(
            machine_id, {"auto_hibernate": seconds != 0, "hibernate_after_seconds": seconds}, **options,
        )

    async def set_idle_ignore_outbound(self, machine_id, ignore, **options) -> Operation:
        return await self._client.update_lifecycle_policy(
            machine_id, {"activity": {"protect_outbound_connections": not ignore}}, **options,
        )

    async def set_delete_after(self, machine_id, *, seconds=None, cron=None, expected_revision=None,
                         expected_hash=None, intent=None):
        """Replace the deadline. Zero seconds clears it."""
        body = {"delete_after": _delete_after(seconds, cron)}
        if expected_revision is None and expected_hash is None:
            expected_revision = (await self._client.machines.spec.get(machine_id))["revision"]
        return await self._client.machines.spec.apply(machine_id, body, expected_revision=expected_revision,
                                                  expected_hash=expected_hash, intent=intent)

    async def reconcile_operation(self, operation_id, *, revision=None, intent=None) -> Operation:
        return await self._client.mutate(item("operations", operation_id) + "/reconcile",
                                      revision=revision, intent=intent)

    async def list_checkpoints(self, machine_id):
        """List VM StatePoints for this machine using the existing snapshot cursor."""
        async for snapshot in self._client.list_snapshots(machine_id):
            if snapshot.get("capture_mode") == "vm":
                yield snapshot

    async def delete_snapshot(self, snapshot_id, *, revision=None, intent=None) -> Operation:
        if revision is None:
            revision = (await self._client.get_snapshot(snapshot_id))["revision"]
        return await self._client.mutate(item("snapshots", snapshot_id), method="DELETE", revision=revision, intent=intent)

    async def verify_snapshot(self, snapshot_id, *, verification: Literal["checksum", "restore"] = "checksum",
                            revision=None, intent=None) -> Operation:
        if revision is None:
            revision = (await self._client.get_snapshot(snapshot_id))["revision"]
        return await self._client.mutate(item("snapshots", snapshot_id) + "/verify", {"verification": verification},
                                       revision=revision, intent=intent)

    async def regions(self) -> RegionInventory:
        """Report observed placement and configured route domains from the installation."""
        config = await self._client.account.config()
        return {**config["placement"], "default_zone": config["default_zone"]}


class MachineIngressResource:
    def __init__(self, client):
        self._client = client

    def get(self, machine_id):
        return self._client.get(_ingress(machine_id))

    def set_settings(self, machine_id, *, revision=None, intent=None, **settings):
        if revision is None:
            revision = (self.get(machine_id))["settings"]["revision"]
        return self._client.mutate(_ingress(machine_id) + "/settings", settings,
                                      method="PUT", revision=revision, intent=intent)

    def set_ssh(self, machine_id, enabled, *, revision=None, intent=None):
        return self.set_settings(machine_id, ssh_enabled=enabled, revision=revision, intent=intent)

    def set_bot_protection(self, machine_id, mode: Literal["off", "on", "sleep_only"], *, revision=None, intent=None):
        return self.set_settings(machine_id, bot_protection=mode, revision=revision, intent=intent)

    def get_default_proxy(self, machine_id):
        return (self.get(machine_id))["default_https"]

    def set_default_proxy(self, machine_id, *, mode: Literal["auto", "manual"], port=None,
                          protocol=None, revision=None, intent=None):
        settings = {"https_mode": mode}
        if port is not None:
            settings["https_port"] = port
        if protocol is not None:
            settings["https_protocol"] = protocol
        return self.set_settings(machine_id, revision=revision, intent=intent, **settings)

    def list_ports(self, machine_id):
        return (self.get(machine_id))["raw_ports"]

    def publish_port(self, machine_id, guest_port, protocols=("tcp",), *, revision=None, intent=None):
        path = item(_ingress(machine_id) + "/raw", str(guest_port))
        return self._client.mutate(path, {"protocols": list(protocols)}, method="PUT", revision=revision, intent=intent)

    def delete_port(self, machine_id, guest_port, *, revision, intent=None):
        path = item(_ingress(machine_id) + "/raw", str(guest_port))
        return self._client.mutate(path, method="DELETE", revision=revision, intent=intent)

    def list_domains(self, machine_id):
        return (self.get(machine_id))["domains"]

    def get_domain(self, machine_id, hostname):
        """Return the observed domain from machine ingress, or None when it is absent."""
        host = hostname.removesuffix(".").lower()
        domains = self.list_domains(machine_id)
        return next((domain for domain in domains if domain["host"] == host), None)

    def plan_domain(self, machine_id, hostname, *, proxy_subdomains=False):
        query = {"proxy_subdomains": True} if proxy_subdomains else {}
        return self._client.get(item(_ingress(machine_id) + "/domains", hostname) + "/plan", **query)

    def confirm_domain(self, machine_id, hostname, *, confirm: Literal[True], proxy_subdomains=None, intent=None):
        if confirm is not True:
            raise ValueError("domain issuance requires confirm=True")
        path = item(_ingress(machine_id) + "/domains", hostname)
        payload = {"confirm": True}
        if proxy_subdomains is not None:
            payload["proxy_subdomains"] = proxy_subdomains
        return self._client.mutate(path, payload, method="PUT", intent=intent)

    def delete_domain(self, machine_id, hostname, *, revision, intent=None):
        path = item(_ingress(machine_id) + "/domains", hostname)
        return self._client.mutate(path, method="DELETE", revision=revision, intent=intent)

    def get_network_policy(self, machine_id):
        return self._client.get(item("machines", machine_id) + "/networks")

    def get_egress_allowlist(self, machine_id):
        return self._client.get(item("machines", machine_id) + "/egress-allowlist")

    def set_egress_allowlist(self, machine_id, entries, *, revision=None, intent=None):
        if revision is None:
            revision = self.get_egress_allowlist(machine_id)["revision"]
        return self._client.mutate(item("machines", machine_id) + "/egress-allowlist",
                                   {"entries": list(entries)}, method="PUT", revision=revision, intent=intent)

    def set_network_policy(self, machine_id, networks, *, revision, intent=None):
        return self._client.mutate(item("machines", machine_id) + "/networks",
                                      {"networks": list(networks)}, method="PUT", revision=revision, intent=intent)

    def update_service(self, service_id, settings, *, revision, intent=None) -> Operation:
        return self._client.mutate(item("services", service_id), settings, method="PATCH",
                                        revision=revision, intent=intent)

    def create_named_proxy(self, machine_id, name, port, *, protocol: Literal["http", "https"] = "http",
                                 revision=None, intent=None, **settings) -> Operation:
        if protocol not in ("http", "https"):
            raise ValueError("named proxies require HTTP or HTTPS")
        body = {**settings, "name": name, "guest_port": port, "protocol": protocol}
        return self._client.expose(machine_id, body, revision=revision, intent=intent)

    def list_named_proxies(self, machine_id):
        for service in self._client.list_services(machine_id):
            if service["protocol"] in ("http", "https"):
                yield service

    def delete_service(self, service_id, *, revision, intent=None) -> Operation:
        return self._client.mutate(item("services", service_id), method="DELETE", revision=revision, intent=intent)


class AsyncMachineIngressResource:
    def __init__(self, client):
        self._client = client

    async def get(self, machine_id):
        return await self._client.get(_ingress(machine_id))

    async def set_settings(self, machine_id, *, revision=None, intent=None, **settings):
        if revision is None:
            revision = (await self.get(machine_id))["settings"]["revision"]
        return await self._client.mutate(_ingress(machine_id) + "/settings", settings,
                                      method="PUT", revision=revision, intent=intent)

    async def set_ssh(self, machine_id, enabled, *, revision=None, intent=None):
        return await self.set_settings(machine_id, ssh_enabled=enabled, revision=revision, intent=intent)

    async def set_bot_protection(self, machine_id, mode: Literal["off", "on", "sleep_only"], *, revision=None, intent=None):
        return await self.set_settings(machine_id, bot_protection=mode, revision=revision, intent=intent)

    async def get_default_proxy(self, machine_id):
        return (await self.get(machine_id))["default_https"]

    async def set_default_proxy(self, machine_id, *, mode: Literal["auto", "manual"], port=None,
                          protocol=None, revision=None, intent=None):
        settings = {"https_mode": mode}
        if port is not None:
            settings["https_port"] = port
        if protocol is not None:
            settings["https_protocol"] = protocol
        return await self.set_settings(machine_id, revision=revision, intent=intent, **settings)

    async def list_ports(self, machine_id):
        return (await self.get(machine_id))["raw_ports"]

    async def publish_port(self, machine_id, guest_port, protocols=("tcp",), *, revision=None, intent=None):
        path = item(_ingress(machine_id) + "/raw", str(guest_port))
        return await self._client.mutate(path, {"protocols": list(protocols)}, method="PUT", revision=revision, intent=intent)

    async def delete_port(self, machine_id, guest_port, *, revision, intent=None):
        path = item(_ingress(machine_id) + "/raw", str(guest_port))
        return await self._client.mutate(path, method="DELETE", revision=revision, intent=intent)

    async def list_domains(self, machine_id):
        return (await self.get(machine_id))["domains"]

    async def get_domain(self, machine_id, hostname):
        """Return the observed domain from machine ingress, or None when it is absent."""
        host = hostname.removesuffix(".").lower()
        domains = await self.list_domains(machine_id)
        return next((domain for domain in domains if domain["host"] == host), None)

    async def plan_domain(self, machine_id, hostname, *, proxy_subdomains=False):
        query = {"proxy_subdomains": True} if proxy_subdomains else {}
        return await self._client.get(item(_ingress(machine_id) + "/domains", hostname) + "/plan", **query)

    async def confirm_domain(self, machine_id, hostname, *, confirm: Literal[True], proxy_subdomains=None, intent=None):
        if confirm is not True:
            raise ValueError("domain issuance requires confirm=True")
        path = item(_ingress(machine_id) + "/domains", hostname)
        payload = {"confirm": True}
        if proxy_subdomains is not None:
            payload["proxy_subdomains"] = proxy_subdomains
        return await self._client.mutate(path, payload, method="PUT", intent=intent)

    async def delete_domain(self, machine_id, hostname, *, revision, intent=None):
        path = item(_ingress(machine_id) + "/domains", hostname)
        return await self._client.mutate(path, method="DELETE", revision=revision, intent=intent)

    async def get_network_policy(self, machine_id):
        return await self._client.get(item("machines", machine_id) + "/networks")

    async def get_egress_allowlist(self, machine_id):
        return await self._client.get(item("machines", machine_id) + "/egress-allowlist")

    async def set_egress_allowlist(self, machine_id, entries, *, revision=None, intent=None):
        if revision is None:
            revision = (await self.get_egress_allowlist(machine_id))["revision"]
        return await self._client.mutate(item("machines", machine_id) + "/egress-allowlist",
                                         {"entries": list(entries)}, method="PUT", revision=revision, intent=intent)

    async def set_network_policy(self, machine_id, networks, *, revision, intent=None):
        return await self._client.mutate(item("machines", machine_id) + "/networks",
                                      {"networks": list(networks)}, method="PUT", revision=revision, intent=intent)

    async def update_service(self, service_id, settings, *, revision, intent=None) -> Operation:
        return await self._client.mutate(item("services", service_id), settings, method="PATCH",
                                        revision=revision, intent=intent)

    async def create_named_proxy(self, machine_id, name, port, *, protocol: Literal["http", "https"] = "http",
                                 revision=None, intent=None, **settings) -> Operation:
        if protocol not in ("http", "https"):
            raise ValueError("named proxies require HTTP or HTTPS")
        body = {**settings, "name": name, "guest_port": port, "protocol": protocol}
        return await self._client.expose(machine_id, body, revision=revision, intent=intent)

    async def list_named_proxies(self, machine_id):
        async for service in self._client.list_services(machine_id):
            if service["protocol"] in ("http", "https"):
                yield service

    async def delete_service(self, service_id, *, revision, intent=None) -> Operation:
        return await self._client.mutate(item("services", service_id), method="DELETE", revision=revision, intent=intent)


class DesktopSessionsResource:
    def __init__(self, client):
        self._client = client

    def get(self, session_id):
        return self._client.get(_desktop(session_id))

    def renew(self, session_id, *, ttl_seconds=None, intent=None):
        body = {} if ttl_seconds is None else {"ttl_seconds": ttl_seconds}
        return self._client.mutate(_desktop(session_id) + "/renew", body, intent=intent)

    def resize(self, session_id, width, height, *, display_generation, intent=None):
        body = {"width": width, "height": height, "display_generation": display_generation}
        return self._client.mutate(_desktop(session_id) + "/display", body, intent=intent)

    def launch_app(self, session_id, app_id, *, intent=None) -> DesktopAppLaunch:
        return self._client.mutate(_desktop(session_id) + "/apps", {"id": app_id}, intent=intent)


class AsyncDesktopSessionsResource:
    def __init__(self, client):
        self._client = client

    async def get(self, session_id):
        return await self._client.get(_desktop(session_id))

    async def renew(self, session_id, *, ttl_seconds=None, intent=None):
        body = {} if ttl_seconds is None else {"ttl_seconds": ttl_seconds}
        return await self._client.mutate(_desktop(session_id) + "/renew", body, intent=intent)

    async def resize(self, session_id, width, height, *, display_generation, intent=None):
        body = {"width": width, "height": height, "display_generation": display_generation}
        return await self._client.mutate(_desktop(session_id) + "/display", body, intent=intent)

    async def launch_app(self, session_id, app_id, *, intent=None) -> DesktopAppLaunch:
        return await self._client.mutate(_desktop(session_id) + "/apps", {"id": app_id}, intent=intent)
