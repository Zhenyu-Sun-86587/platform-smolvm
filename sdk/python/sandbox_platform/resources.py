"""Resource groups shared by the sync and async clients."""

from types import SimpleNamespace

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


MACHINES = {
    "list": "list_machines", "get": "get_machine", "create": "create_machine", "delete": "delete_machine",
    "action": "change_power", "metrics": "get_machine_metrics", "resources": "get_machine_resources",
    "configure_resources": "configure_resources", "fork": "fork", "fork_batch": "fork_batch", "clone": "clone",
    "standby": "standby", "hibernate": "hibernate", "rollback": "rollback_vm", "lifecycle": "get_lifecycle_status",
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
    "start": "start_exec", "list": "list_execs", "get": "get_exec", "cancel": "cancel_exec", "stdin": "exec_stdin",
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
                   "set_idle_ignore_outbound", "set_delete_after"):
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
