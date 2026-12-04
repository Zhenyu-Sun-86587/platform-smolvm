"""Authenticated clients for the Sandbox Platform management plane."""

from .agent_sessions import (
    AgentEventGap, AgentMessage, AgentRunResult, AgentSend, AgentSession, AgentSessionsResource,
    AgentStart, AgentTurn, AsyncAgentSessionsResource,
)
from ._wire import Event, Mutation, TERMINAL_OPERATIONS, item as _item
from .async_client import AsyncClient
from .automations import AsyncAutomationsResource, AutomationLog, AutomationRun, AutomationsResource
from .credential_accounts import AsyncCredentialAccountsResource, CredentialAccountsResource
from .devices import (
    AsyncDeviceAuthorizationsResource, AsyncDevicesResource, AsyncGuestGrantsResource,
    DeviceAuthorizationsResource, DeviceExchangeProof, DevicesResource, GuestGrantsResource,
)
from .environment import (
    AsyncEnvironmentEntriesResource, AsyncEnvironmentResource, EnvironmentEntriesResource, EnvironmentResource,
    EnvironmentRevision, HostBoundTrustReceipt, HostBoundTrustStatus,
)
from .integrations import (
    AsyncComposioResource, ComposioExecution, ComposioExecutionUnknown, ComposioResource, ComposioToolError,
)
from .client import Client
from .computer import (
    AsyncComputerResource, ComputerAction, ComputerActionOptions, ComputerApp, ComputerDisplay,
    ComputerDropTarget, ComputerError, ComputerFence, ComputerPoint, ComputerReceipt, ComputerRect,
    ComputerResource, ComputerScreenshot, ComputerScreenshotOptions, ComputerStep, ComputerStepResult,
    ComputerTransform, screenshot_point,
)
from .computer_models import (
    ClaudeComputerCall, ComputerSafetyCheck, OpenAIComputerCall, from_claude_computer_call,
    from_openai_computer_call, to_claude_computer_result, to_claude_cursor_position,
    to_openai_computer_screenshot,
)
from .errors import (
    FilesystemError, MachineFileExistsError, MachineFileNotFoundError, MachineIsADirectoryError,
    MachineNotADirectoryError, MachinePermissionError,
    OperationCancelledError, OperationError, OperationPartialError, OperationUnknownError, PlatformError,
    ProcessError, UnknownOutcomeError, WaitCancelled, WaitTimeout,
)
from .files import (
    AsyncFileSystemResource, FileCapabilities, FileEntry, FileLocation, FileOverwrite, FilePage, FilePath,
    FileSystemResource, FileTransfer, FileTransferItem, FileView,
)
from .guest import AsyncGuestClient, GuestClient, GuestCredentialTransportError, GuestError
from .guest_local_bridge import AsyncGuestLocalBridgeResource, GuestLocalBridgeResource
from .guest_self_delete import GuestSelfDeleteIntent, GuestSelfDeleteUnknownError
from .machine_products import (
    AsyncDesktopSessionsResource, AsyncMachineIngressResource, DesktopAppLaunch, DesktopSessionsResource,
    MachineIngressResource,
)
from .machine_storage import (
    AsyncMachineBackupsResource, AsyncMachineStorageResource, BucketRemoteRef, BucketStorageStatus,
    MachineBackup, MachineBackupSchedule, MachineBackupsResource, MachineStorageResource,
)
from .migrations import (
    AsyncMigrationsResource, MigrationBootEnvironmentProof, MigrationBootExecution, MigrationMode, MigrationsResource,
    MigrationStatus,
)
from .personal_account import (
    AccountConfig, AccountPlacement, AccountResource, AccountSSHKey, AsyncAccountResource, PersonalAccount, RegionInventory,
)
from .snapshot_versions import AsyncSnapshotVersionsResource, SnapshotVersionsResource
from .machine_spec import AsyncMachineSpecsResource, MachineSpecBuilder, MachineSpecsResource
from .types import (
    ExecChunk, ExecGap, ExecResult, GuestFileEntry, GuestFileUpload, GuestIdentity, LifecycleStatus, Machine, MachineMetrics, MemoryForkBackend,
    MachineTokenScope, Operation, Organization, RunningLease, Service, Snapshot, SystemMetrics, Task, TaskOutput,
)
