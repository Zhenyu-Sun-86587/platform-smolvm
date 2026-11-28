"""Public Composio connections, tool receipts, and project configuration."""

from typing import Literal, TypedDict

from ._wire import item
from .errors import PlatformError, UnknownOutcomeError

_COMPOSIO = "integrations/composio"
_CONNECTIONS = _COMPOSIO + "/connections"
_EXECUTIONS = _COMPOSIO + "/executions"
_PROJECT = _COMPOSIO + "/project"


class ComposioExecution(TypedDict, total=False):
    id: str
    toolkit: str
    tool_slug: str
    connection_id: str
    schema_hash: str
    state: Literal["preparing", "dispatching", "completed", "failed", "blocked", "not_dispatched", "unknown"]
    effect: Literal["none", "applied", "unknown"]
    code: str
    provider_log_id: str
    provider_request_id: str
    provider_session_id: str
    data: object
    updated_at: int


class ComposioToolError(Exception):
    def __init__(self, execution: ComposioExecution):
        self.execution = execution
        self.execution_id = execution["id"]
        self.effect = execution["effect"]
        state = execution["state"]
        default_code = "COMPOSIO_RECEIPT_ONLY" if state == "completed" else "COMPOSIO_TOOL_" + state.upper()
        self.code = execution.get("code") or default_code
        super().__init__(self.code)


class ComposioExecutionUnknown(Exception):
    code = "COMPOSIO_OUTCOME_UNKNOWN"
    effect = "unknown"

    def __init__(self, execution_id, *, intent, execution=None):
        self.execution_id = execution_id
        self.intent = intent
        self.execution = execution
        super().__init__(f"Composio outcome is unknown. Query execution {execution_id} before submitting another call.")


def _successful_execution(execution, intent):
    if execution["state"] in ("unknown", "dispatching") or execution["effect"] == "unknown":
        raise ComposioExecutionUnknown(execution["id"], intent=intent, execution=execution)
    if execution["state"] != "completed" or execution.get("code") or "data" not in execution:
        raise ComposioToolError(execution)
    return execution


def _bindings(machine_id):
    return item(_COMPOSIO + "/machines", machine_id) + "/bindings"


def _optional(name, value):
    return {} if value is None else {name: value}


class ComposioResource:
    def __init__(self, client):
        self._client = client

    def list(self, *, toolkit=None, limit=100):
        return self._client.pages(_CONNECTIONS, limit=limit, **_optional("toolkit", toolkit))

    def connect(self, toolkit, alias, *, intent=None):
        return self._client.mutate(_CONNECTIONS, {"toolkit": toolkit, "alias": alias}, intent=intent)

    def get(self, connection_id):
        return self._client.get(item(_CONNECTIONS, connection_id))

    def cancel(self, connection_id, *, intent=None):
        return self._client.mutate(item(_CONNECTIONS, connection_id) + "/cancel", intent=intent)

    def list_bindings(self, machine_id):
        return (self._client.get(_bindings(machine_id)))["items"]

    def bind(self, machine_id, toolkit, connection, *, intent=None):
        return self._client.mutate(item(_bindings(machine_id), toolkit), {"connection": connection},
                                      method="PUT", intent=intent)

    def catalogue(self, toolkit, connection):
        return self._client.get(_COMPOSIO + "/catalogue", toolkit=toolkit, connection=connection)

    def catalogue_source(self, toolkit, connection, *, automation=False):
        params = {"toolkit": toolkit, "connection": connection,
                  "format": "automation-typescript" if automation else "typescript"}
        return (self._client._request("GET", _COMPOSIO + "/catalogue", params=params)).text

    def execute(self, slug, toolkit, connection, arguments, *, schema_hash=None, intent=None) -> ComposioExecution:
        """Return the execution receipt, including provider state and effect."""
        body = {"toolkit": toolkit, "connection": connection, "arguments": arguments,
                **_optional("schema_hash", schema_hash)}
        return self._client.mutate(item(_COMPOSIO + "/tools", slug) + "/execute", body, intent=intent)

    def invoke(self, toolkit, slug, connection, arguments, *, schema_hash=None, intent=None) -> ComposioExecution:
        """Require confirmed provider success. The execution key remains queryable after a lost response."""
        intent = intent or self._client.intent()
        try:
            execution = self.execute(slug, toolkit, connection, arguments, schema_hash=schema_hash, intent=intent)
        except UnknownOutcomeError as error:
            raise ComposioExecutionUnknown(error.execution_id or intent.key, intent=intent) from error
        except PlatformError as error:
            if error.status < 500 and error.effect != "unknown":
                raise
            raise ComposioExecutionUnknown(intent.key, intent=intent) from error
        return _successful_execution(execution, intent)

    def wait_connection(self, connection_id, *, timeout=180, on_update=None, cancel_event=None):
        return self._client._wait_for(
            item(_CONNECTIONS, connection_id), "Composio connection", connection_id,
            lambda connection: connection["status"] != "pending", timeout, on_update, cancel_event,
        )

    def execution(self, execution_id) -> ComposioExecution:
        return self._client.get(item(_EXECUTIONS, execution_id))

    def provider_log(self, execution_id):
        return self._client.get(item(_EXECUTIONS, execution_id) + "/provider-log")

    def project(self):
        return self._client.get(_PROJECT)

    def project_usage(self):
        return self._client.get(_PROJECT + "/usage")

    def configure_project(self, config, *, intent=None):
        return self._client.mutate(_PROJECT, config, method="PUT", intent=intent)

    def set_webhook(self, url, *, intent=None):
        return self._client.mutate(_PROJECT + "/webhook", {"url": url}, method="PUT", intent=intent)


class AsyncComposioResource:
    def __init__(self, client):
        self._client = client

    def list(self, *, toolkit=None, limit=100):
        return self._client.pages(_CONNECTIONS, limit=limit, **_optional("toolkit", toolkit))

    async def connect(self, toolkit, alias, *, intent=None):
        return await self._client.mutate(_CONNECTIONS, {"toolkit": toolkit, "alias": alias}, intent=intent)

    async def get(self, connection_id):
        return await self._client.get(item(_CONNECTIONS, connection_id))

    async def cancel(self, connection_id, *, intent=None):
        return await self._client.mutate(item(_CONNECTIONS, connection_id) + "/cancel", intent=intent)

    async def list_bindings(self, machine_id):
        return (await self._client.get(_bindings(machine_id)))["items"]

    async def bind(self, machine_id, toolkit, connection, *, intent=None):
        return await self._client.mutate(item(_bindings(machine_id), toolkit), {"connection": connection},
                                      method="PUT", intent=intent)

    async def catalogue(self, toolkit, connection):
        return await self._client.get(_COMPOSIO + "/catalogue", toolkit=toolkit, connection=connection)

    async def catalogue_source(self, toolkit, connection, *, automation=False):
        params = {"toolkit": toolkit, "connection": connection,
                  "format": "automation-typescript" if automation else "typescript"}
        return (await self._client._request("GET", _COMPOSIO + "/catalogue", params=params)).text

    async def execute(self, slug, toolkit, connection, arguments, *, schema_hash=None, intent=None) -> ComposioExecution:
        """Return the execution receipt, including provider state and effect."""
        body = {"toolkit": toolkit, "connection": connection, "arguments": arguments,
                **_optional("schema_hash", schema_hash)}
        return await self._client.mutate(item(_COMPOSIO + "/tools", slug) + "/execute", body, intent=intent)

    async def invoke(self, toolkit, slug, connection, arguments, *, schema_hash=None, intent=None) -> ComposioExecution:
        """Require confirmed provider success. The execution key remains queryable after a lost response."""
        intent = intent or await self._client.intent()
        try:
            execution = await self.execute(slug, toolkit, connection, arguments, schema_hash=schema_hash, intent=intent)
        except UnknownOutcomeError as error:
            raise ComposioExecutionUnknown(error.execution_id or intent.key, intent=intent) from error
        except PlatformError as error:
            if error.status < 500 and error.effect != "unknown":
                raise
            raise ComposioExecutionUnknown(intent.key, intent=intent) from error
        return _successful_execution(execution, intent)

    async def wait_connection(self, connection_id, *, timeout=180, on_update=None, cancel_event=None):
        return await self._client._wait_for(
            item(_CONNECTIONS, connection_id), "Composio connection", connection_id,
            lambda connection: connection["status"] != "pending", timeout, on_update, cancel_event,
        )

    async def execution(self, execution_id) -> ComposioExecution:
        return await self._client.get(item(_EXECUTIONS, execution_id))

    async def provider_log(self, execution_id):
        return await self._client.get(item(_EXECUTIONS, execution_id) + "/provider-log")

    async def project(self):
        return await self._client.get(_PROJECT)

    async def project_usage(self):
        return await self._client.get(_PROJECT + "/usage")

    async def configure_project(self, config, *, intent=None):
        return await self._client.mutate(_PROJECT, config, method="PUT", intent=intent)

    async def set_webhook(self, url, *, intent=None):
        return await self._client.mutate(_PROJECT + "/webhook", {"url": url}, method="PUT", intent=intent)
