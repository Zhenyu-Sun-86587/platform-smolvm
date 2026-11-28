"""Resource groups shared by the sync and async clients."""

from types import SimpleNamespace

from .agent_sessions import AgentSessionsResource, AsyncAgentSessionsResource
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
    client.machines.spec = AsyncMachineSpecsResource(client) if asynchronous else MachineSpecsResource(client)
    client.machine_backups = client.machines.backups = (
        AsyncMachineBackupsResource(client) if asynchronous else MachineBackupsResource(client)
    )
    client.machine_storage = client.machines.storage = (
        AsyncMachineStorageResource(client) if asynchronous else MachineStorageResource(client)
    )
    client.operations = group(client, OPERATIONS)
    client.computer = client.machines.computer = (
        AsyncComputerResource(client) if asynchronous else ComputerResource(client)
    )
    client.account = AsyncAccountResource(client) if asynchronous else AccountResource(client)
    client.agents = client.machines.agents = (
        AsyncAgentSessionsResource(client) if asynchronous else AgentSessionsResource(client)
    )
    client.tasks = client.machines.tasks = group(client, TASKS)
    client.execs = client.machines.execs = group(client, EXECS)
    client.files = client.machines.files = group(client, FILES)
    resource = AsyncFileSystemResource(client) if asynchronous else FileSystemResource(client)
    client.fs = client.machines.fs = client.files.v2 = resource
    client.snapshots = group(client, {
        "list": "list_snapshots", "get": "get_snapshot", "capture": "capture", "checkpoint": "checkpoint",
        "restore": "restore",
    })
    versions = AsyncSnapshotVersionsResource(client) if asynchronous else SnapshotVersionsResource(client)
    client.snapshots.versions = versions.versions
    client.snapshots.create = versions.create
    client.snapshots.set_current_version = versions.set_current_version
    client.snapshots.restore_version = versions.restore
    client.snapshots.archive = versions.archive
    client.snapshots.unarchive = versions.unarchive
    client.snapshots.transfer = versions.transfer
    client.snapshot_versions = versions
    client.volumes = group(client, {
        "list": "list_volumes", "create": "create_volume", "get": "get_volume", "grow": "grow_volume",
        "delete": "delete_volume", "list_snapshots": "list_volume_snapshots", "create_snapshot": "create_volume_snapshot",
        "get_snapshot": "get_volume_snapshot", "delete_snapshot": "delete_volume_snapshot",
        "clone_snapshot": "clone_volume_snapshot", "list_attachments": "list_volume_attachments",
        "attach": "attach_volume", "detach": "detach_volume",
    })
    client.networks = group(client, {
        "list": "list_private_networks", "get_machine": "get_machine_network", "set_defaults": "set_network_defaults",
        "get_wake_rule": "get_private_packet_wake_rule", "set_wake_rule": "set_private_packet_wake_rule",
    })
    client.tokens = group(client, {"list": "list_tokens", "issue": "issue_token", "revoke": "revoke_token"})
    client.services = group(client, {"list": "list_services", "get": "get_service", "expose": "expose"})
    client.backups = group(client, {
        "list": "list_backups", "get": "get_backup", "list_policies": "list_backup_policies", "run": "run_backup",
    })
    client.workers = group(client, {
        "list": "list_workers", "get": "get_worker", "set_mode": "set_worker_mode",
        "revoke_enrollment": "revoke_worker_enrollment",
    })
    client.desktop = group(client, {
        "list": "list_desktop_sessions", "create": "create_desktop_session",
        "close": "close_desktop_session", "connect": "desktop_socket",
    })
