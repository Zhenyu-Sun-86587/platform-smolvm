"""Resource groups shared by the sync and async clients."""

from types import SimpleNamespace
from typing import Generic, TypeVar

from ._wire import TERMINAL_OPERATIONS, TERMINAL_TASKS, exec_page, item, relative, revision_wait, state_wait, task_page

from .errors import response_error
from .agent_sessions import AgentSessionsResource, AsyncAgentSessionsResource
from .automations import AsyncAutomationsResource, AutomationsResource
from .credential_accounts import AsyncCredentialAccountsResource, CredentialAccountsResource
from .devices import (
    AsyncDeviceAuthorizationsResource, AsyncDevicesResource, AsyncGuestGrantsResource,
    DeviceAuthorizationsResource, DevicesResource, GuestGrantsResource,
)
from .environment import (
    AsyncEnvironmentEntriesResource, AsyncEnvironmentResource, EnvironmentEntriesResource, EnvironmentResource,
)
from .integrations import AsyncComposioResource, ComposioResource
from .machine_products import (
    AsyncDesktopSessionsResource, AsyncMachineIngressResource, AsyncMachineProductResource, DesktopSessionsResource,
    MachineIngressResource, MachineProductResource, suggest_name,
)
from .migrations import AsyncMigrationsResource, MigrationsResource
from .computer import AsyncComputerResource, ComputerResource
from .files import AsyncFileSystemResource, FileSystemResource
from .machine_spec import AsyncMachineSpecsResource, MachineSpecsResource
from .machine_storage import (AsyncMachineBackupsResource, AsyncMachineStorageResource,
                              MachineBackupsResource, MachineStorageResource)
from .snapshot_versions import AsyncSnapshotVersionsResource, SnapshotVersionsResource
from .personal_account import AccountResource, AsyncAccountResource


OperationResult = TypeVar("OperationResult")
MachineResult = TypeVar("MachineResult")


def system_create_placement(profiles):
    local = None
    for profile in profiles:
        boot = profile.get("capabilities", {}).get("boot.system", {})
        runtime_id = profile.get("runtime_instance_id")
        if not runtime_id or not (boot.get("supported") or boot.get("status") == "supported"):
            continue
        if profile.get("worker_id") not in (None, "", "local-worker"):
            return {"boot_mode": "system", "placement": {"mode": "auto"}}
        if local is None:
            local = runtime_id
    if local is not None:
        return {"boot_mode": "system", "runtime_instance_id": local}
    raise ValueError("No registered runtime supports boot.system")


class Observations(Generic[OperationResult, MachineResult]):
    """Transport-independent resource reads shared by sync and async clients."""

    _relative = staticmethod(relative)

    @staticmethod
    def _check(response):
        if not response.is_success:
            raise response_error(response)
        return response

    def get_operation(self, operation_id) -> OperationResult:
        return self.get(item("operations", operation_id))

    def get_machine(self, id) -> MachineResult:
        return self.get(item("machines", id))

    def wait_operation(self, operation_id, timeout=180, *, on_update=None, cancel_event=None) -> OperationResult:
        """Observe any terminal state. Cancelling stops only the observation."""
        return self._wait_for(item("operations", operation_id) + "/wait", "operation", operation_id,
                              lambda op: on_update is None or op["state"] in TERMINAL_OPERATIONS, timeout, on_update, cancel_event,
                              change=revision_wait("terminal", on_update))

    def wait(self, operation_id, timeout=180):
        return self.wait_operation(operation_id, timeout)

    def wait_ready(self, machine_id, timeout=180, *, on_update=None, cancel_event=None) -> MachineResult:
        return self._wait_for(item("machines", machine_id) + "/wait", "machine readiness", machine_id,
                              lambda m: m["ready"], timeout, on_update, cancel_event,
                              change=revision_wait("ready", on_update, "readiness_revision"))

    def wait_exec_ready(self, machine_id, timeout=180, *, cancel_event=None) -> MachineResult:
        """Wait for the platform to verify Exec on the current boot."""
        return self._wait_for(item("machines", machine_id) + "/wait", "machine Exec readiness", machine_id,
                              lambda _: True, timeout, None, cancel_event, change=revision_wait("exec", None))

    def wait_ssh_ready(self, machine_id, timeout=180, *, cancel_event=None) -> MachineResult:
        """Wait for the platform to verify SSH on the current boot."""
        return self._wait_for(item("machines", machine_id) + "/wait", "machine SSH readiness", machine_id,
                              lambda _: True, timeout, None, cancel_event, change=revision_wait("ssh", None))

    def wait_capability(self, machine_id, capability, timeout=180, *, cancel_event=None) -> MachineResult:
        """Wait until the server verifies a capability on the current machine binding."""
        return self._wait_for(item("machines", machine_id) + "/wait", "machine capability", machine_id,
                              lambda _: True, timeout, None, cancel_event,
                              change=lambda _: {"until": "capability", "capability": capability})

    def wait_task(self, task_id, timeout=180, *, on_update=None, cancel_event=None, **scope):
        return self._wait_for(item("tasks", task_id), "task", task_id, lambda task: task["state"] in TERMINAL_TASKS,
                              timeout, on_update, cancel_event, change=state_wait, **self._task_scope(**scope))

    def wait_exec(self, exec_id, timeout=180, *, on_update=None, cancel_event=None, foreground=False):
        def change(previous):
            return {**state_wait(previous), **({"foreground": "true"} if foreground else {})}

        return self._wait_for(item("execs", exec_id), "exec", exec_id, lambda result: result["done"],
                              timeout, on_update, cancel_event, change=change)

    def _task_scope(self):
        return {}

    def task_output(self, task_id, stream="stdout", offset=0, *, wait=True, **options):
        """Yield (start, bytes, next, gap). A subsequent call resumes from next."""
        return self._output(lambda pos: self.read_task_output(task_id, stream, pos, wait=wait, **options),
                            offset, wait, task_page)

    def exec_output(self, exec_id, cursor=0, *, limit=65536, wait=True):
        """Yield Exec pages with stream, base64 data, byte cursors and terminal status."""
        return self._output(lambda pos: self.read_exec_output(exec_id, pos, limit=limit, wait=wait),
                            cursor, wait, exec_page)

    def list_operations(self, *, limit=100, **filters):
        return self.pages("operations", limit=limit, **filters)

    def list_backup_policies(self):
        return self.pages("backups/policies")

    def list_backups(self, *, policy_id=None):
        return self.pages("backups", **({"policy_id": policy_id} if policy_id else {}))

    def list_private_networks(self, *, limit=100):
        return self.pages("networks", limit=limit)

    def list_volumes(self, *, limit=100):
        return self.pages("volumes", limit=limit)

    def list_volume_snapshots(self, volume_id, *, limit=100):
        return self.pages(item("volumes", volume_id) + "/snapshots", limit=limit)

    def list_volume_attachments(self, machine_id, *, limit=100):
        return self.pages(item("machines", machine_id) + "/volume-attachments", limit=limit)

    def list_workers(self, *, limit=100):
        return self.pages("workers", limit=limit)

    def list_runtime_profiles(self, *, limit=100):
        return self.pages("runtime-profiles", limit=limit)

    def system_placement(self):
        """Discover the create fields for a System template."""
        return system_create_placement(self.list_runtime_profiles())

    def list_desktop_sessions(self, machine_id, *, limit=100):
        return self.pages(item("machines", machine_id) + "/desktop-sessions", limit=limit)

    def list_tokens(self):
        return self.pages("tokens")

    def list_machines(self, *, limit=100, labels: list[str] | tuple[str, ...] | None = None, **filters):
        """Iterate machines matching every label selector, such as ("env=preview", "gpu")."""
        if labels is not None:
            if "label" in filters:
                raise TypeError("use either labels or label")
            filters["label"] = labels
        return self.pages("machines", limit=limit, **filters)

    def list_machines_page(self, *, limit=100, cursor="", labels: list[str] | tuple[str, ...] = ()):
        """Read one page with the same label selectors as list_machines."""
        return self.get("machines", limit=limit, cursor=cursor, label=labels)

    def list_tasks(self, machine_id, *, limit=100):
        return self.pages(item("machines", machine_id) + "/tasks", limit=limit)

    def list_execs(self, machine_id, *, limit=100):
        return self.pages(item("machines", machine_id) + "/execs", limit=limit)


MACHINES = {
    "list": "list_machines", "get": "get_machine", "create": "create_machine", "delete": "delete_machine",
    "system_placement": "system_placement",
    "list_page": "list_machines_page",
    "wait_ready": "wait_ready", "action": "change_power", "metrics": "get_machine_metrics", "resources": "get_machine_resources",
    "wait_exec_ready": "wait_exec_ready", "wait_ssh_ready": "wait_ssh_ready",
    "wait_capability": "wait_capability",
    "configure_resources": "configure_resources", "fork": "fork", "fork_batch": "fork_batch", "clone": "clone",
    "standby": "standby", "hibernate": "hibernate", "reboot": "reboot", "rollback": "rollback_vm", "lifecycle": "get_lifecycle_status",
    "update_lifecycle_policy": "update_lifecycle_policy", "activity": "activity",
    "running_leases": "list_running_leases", "acquire_running_lease": "acquire_running_lease",
    "renew_running_lease": "renew_running_lease", "release_running_lease": "release_running_lease",
}
OPERATIONS = {
    "get": "get_operation", "list": "list_operations", "wait": "wait_operation",
    "wait_success": "wait_operation_success", "cancel": "cancel_operation", "retry_fork_targets": "retry_fork_targets",
    "placement": "get_placement", "guest_self_delete": "guest_self_delete_operation",
}
TASKS = {
    "start": "start_task", "list": "list_tasks", "get": "get_task", "cancel": "cancel_task",
    "read_output": "read_task_output", "output": "task_output", "wait": "wait_task", "wait_success": "wait_task_success",
}
EXECS = {
    "start": "start_exec", "run": "run_exec", "list": "list_execs", "get": "get_exec", "cancel": "cancel_exec", "stdin": "exec_stdin",
    "resize": "resize_exec", "read_output": "read_exec_output", "output": "exec_output", "wait": "wait_exec",
    "wait_success": "wait_exec_success",
}
FILES = {
    "list": "list_files", "upload": "upload_file", "download": "download_file_range", "upload_bytes": "upload_file_bytes",
}


def group(client, methods):
    return SimpleNamespace(**{name: getattr(client, method) for name, method in methods.items()})


def register_resources(client, *, asynchronous=False):
    client.machines = group(client, MACHINES)
    products = AsyncMachineProductResource(client) if asynchronous else MachineProductResource(client)
    for method in ("rename", "set_auto_suspend_timeout", "set_auto_hibernate_timeout",
                   "set_idle_ignore_outbound", "set_delete_after", "logs", "suggest_available_name"):
        setattr(client.machines, method, getattr(products, method))
    client.machines.suggest_name = suggest_name
    client.machines.usage = client.get_machine_metrics
    client.regions = SimpleNamespace(list=products.regions)
    client.automations = client.machines.automations = (
        AsyncAutomationsResource(client) if asynchronous else AutomationsResource(client)
    )
    client.migrations = client.machines.migrations = (
        AsyncMigrationsResource(client) if asynchronous else MigrationsResource(client)
    )
    client.machines.spec = AsyncMachineSpecsResource(client) if asynchronous else MachineSpecsResource(client)
    for method in ("get_labels", "add_labels", "remove_labels"):
        setattr(client.machines, method, getattr(client.machines.spec, method))
    client.machine_backups = client.machines.backups = (
        AsyncMachineBackupsResource(client) if asynchronous else MachineBackupsResource(client)
    )
    client.machine_storage = client.machines.storage = (
        AsyncMachineStorageResource(client) if asynchronous else MachineStorageResource(client)
    )
    client.operations = group(client, OPERATIONS)
    client.operations.reconcile = products.reconcile_operation
    client.computer = client.machines.computer = (
        AsyncComputerResource(client) if asynchronous else ComputerResource(client)
    )
    client.account = AsyncAccountResource(client) if asynchronous else AccountResource(client)
    client.credential_accounts = AsyncCredentialAccountsResource(client) if asynchronous else CredentialAccountsResource(client)
    client.devices = AsyncDevicesResource(client) if asynchronous else DevicesResource(client)
    client.device_authorizations = (
        AsyncDeviceAuthorizationsResource(client) if asynchronous else DeviceAuthorizationsResource(client)
    )
    client.devices.authorizations = client.device_authorizations
    client.guest_grants = client.machine_tokens = (
        AsyncGuestGrantsResource(client) if asynchronous else GuestGrantsResource(client)
    )
    client.environment = AsyncEnvironmentResource(client) if asynchronous else EnvironmentResource(client)
    entries = AsyncEnvironmentEntriesResource if asynchronous else EnvironmentEntriesResource
    client.env, client.secrets = entries(client, "env"), entries(client, "secret")
    client.composio = client.integrations = AsyncComposioResource(client) if asynchronous else ComposioResource(client)
    client.agents = client.machines.agents = (
        AsyncAgentSessionsResource(client) if asynchronous else AgentSessionsResource(client)
    )
    client.tasks = client.machines.tasks = group(client, TASKS)
    client.execs = client.machines.execs = group(client, EXECS)
    client.files = client.machines.files = group(client, FILES)
    resource = AsyncFileSystemResource(client) if asynchronous else FileSystemResource(client)
    client.fs = client.machines.fs = client.files.v2 = resource
    client.files.mkdir = resource.mkdir
    client.files.rename = resource.rename
    client.files.delete = resource.remove
    client.files.copy = resource.copy
    client.snapshots = group(client, {
        "list": "list_snapshots", "get": "get_snapshot", "capture": "capture", "checkpoint": "checkpoint",
        "restore": "restore",
    })
    versions = AsyncSnapshotVersionsResource(client) if asynchronous else SnapshotVersionsResource(client)
    client.snapshots.delete = products.delete_snapshot
    client.snapshots.verify = products.verify_snapshot
    client.snapshots.versions = versions.versions
    client.snapshots.create = versions.create
    client.snapshots.set_current_version = versions.set_current_version
    client.snapshots.restore_version = versions.restore
    client.snapshots.archive = versions.archive
    client.snapshots.unarchive = versions.unarchive
    client.snapshots.transfer = versions.transfer
    client.snapshot_versions = versions
    client.machines.checkpoints = SimpleNamespace(
        create=client.checkpoint, list=products.list_checkpoints, get=client.get_snapshot,
        delete=products.delete_snapshot, restore=client.rollback_vm,
    )
    client.volumes = group(client, {
        "list": "list_volumes", "create": "create_volume", "get": "get_volume", "grow": "grow_volume",
        "delete": "delete_volume", "list_snapshots": "list_volume_snapshots", "create_snapshot": "create_volume_snapshot",
        "get_snapshot": "get_volume_snapshot", "delete_snapshot": "delete_volume_snapshot",
        "clone_snapshot": "clone_volume_snapshot", "list_attachments": "list_volume_attachments",
        "attach": "attach_volume", "detach": "detach_volume",
    })
    client.disks = client.volumes
    ingress = AsyncMachineIngressResource(client) if asynchronous else MachineIngressResource(client)
    client.ingress = client.machines.ingress = ingress
    client.machines.set_ssh = ingress.set_ssh
    client.machines.set_bot_protection = ingress.set_bot_protection
    client.machines.get_egress_allow = ingress.get_egress_allowlist
    client.machines.set_egress_allow = ingress.set_egress_allowlist
    client.ports = client.machines.ports = SimpleNamespace(
        list=ingress.list_ports, publish=ingress.publish_port, delete=ingress.delete_port,
    )
    client.domains = client.machines.domains = SimpleNamespace(
        list=ingress.list_domains, get=ingress.get_domain, plan=ingress.plan_domain,
        confirm=ingress.confirm_domain, delete=ingress.delete_domain,
    )
    client.networks = group(client, {
        "list": "list_private_networks", "get_machine": "get_machine_network", "set_defaults": "set_network_defaults",
        "get_wake_rule": "get_private_packet_wake_rule", "set_wake_rule": "set_private_packet_wake_rule",
    })
    client.networks.get_policy = ingress.get_network_policy
    client.networks.set_policy = ingress.set_network_policy
    client.networks.get_egress_allowlist = ingress.get_egress_allowlist
    client.networks.set_egress_allowlist = ingress.set_egress_allowlist
    client.tokens = group(client, {"list": "list_tokens", "issue": "issue_token", "revoke": "revoke_token"})
    client.api_keys = group(client, {"list": "list_tokens", "create": "issue_token", "delete": "revoke_token"})
    client.services = group(client, {"list": "list_services", "get": "get_service", "expose": "expose"})
    client.services.delete = ingress.delete_service
    client.services.update = ingress.update_service
    client.proxies = client.machines.proxies = SimpleNamespace(
        get_default=ingress.get_default_proxy, set_default=ingress.set_default_proxy,
        list_named=ingress.list_named_proxies, get_named=client.get_service, create_named=ingress.create_named_proxy,
        update_named=ingress.update_service, delete_named=ingress.delete_service,
    )
    client.backups = group(client, {
        "list": "list_backups", "get": "get_backup", "list_policies": "list_backup_policies", "run": "run_backup",
    })
    client.workers = group(client, {
        "list": "list_workers", "get": "get_worker", "set_mode": "set_worker_mode",
        "revoke_enrollment": "revoke_worker_enrollment",
    })
    client.desktop = client.machines.desktop = group(client, {
        "list": "list_desktop_sessions", "create": "create_desktop_session",
        "close": "close_desktop_session", "connect": "desktop_socket",
    })
    desktop = AsyncDesktopSessionsResource(client) if asynchronous else DesktopSessionsResource(client)
    for method in ("get", "renew", "resize", "launch_app"):
        setattr(client.desktop, method, getattr(desktop, method))
