"""Authenticated clients for the Sandbox Platform management plane."""

from .agent_sessions import (
    AgentEventGap, AgentMessage, AgentRunResult, AgentSend, AgentSession, AgentSessionsResource,
    AgentStart, AgentTurn, AsyncAgentSessionsResource,
)
from ._wire import Event, Mutation, TERMINAL_OPERATIONS, item as _item
from .async_client import AsyncClient
from .client import Client
from .errors import (
    OperationCancelledError, OperationError, OperationPartialError, OperationUnknownError, PlatformError,
    ProcessError, UnknownOutcomeError, WaitCancelled, WaitTimeout,
)
from .files import (
    AsyncFileSystemResource, FileCapabilities, FileEntry, FileLocation, FileOverwrite, FilePage, FilePath,
    FileSystemResource, FileTransfer, FileTransferItem, FileView,
)
from .guest import AsyncGuestClient, GuestClient, GuestCredentialTransportError, GuestError
from .guest_self_delete import GuestSelfDeleteIntent, GuestSelfDeleteUnknownError
from .personal_account import AccountConfig, AccountResource, AccountSSHKey, AsyncAccountResource, PersonalAccount
from .snapshot_versions import AsyncSnapshotVersionsResource, SnapshotVersionsResource
from .machine_spec import AsyncMachineSpecsResource, MachineSpecBuilder, MachineSpecsResource
from .types import (
    ExecChunk, ExecGap, ExecResult, GuestFileEntry, GuestFileUpload, GuestIdentity, LifecycleStatus, Machine, MachineMetrics, MemoryForkBackend,
    Operation, RunningLease, Service, Snapshot, SystemMetrics, Task, TaskOutput,
)
