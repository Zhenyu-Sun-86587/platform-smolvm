"""Platform errors, transport failures, and observed execution results."""

from __future__ import annotations

import re

import httpx


_RECEIPT_LOCATION = re.compile(
    r"/v1/(operations|execs|automation-runs|integrations/composio/(?:connections|executions))/([A-Za-z0-9_-]+)"
)
_RECEIPT_FIELDS = {
    "operations": "operation_id",
    "execs": "exec_id",
    "automation-runs": "run_id",
    "integrations/composio/connections": "connection_id",
    "integrations/composio/executions": "execution_id",
}


class PlatformError(Exception):
    def __init__(self, response: httpx.Response):
        self.response = response
        try:
            self.request = response.request
        except RuntimeError:
            self.request = None
        self.status = response.status_code
        self.detail = {"message": f"HTTP {self.status}"}
        try:
            detail = response.json()["error"]
            if isinstance(detail, dict):
                self.detail = detail
        except (KeyError, ValueError, TypeError):
            pass
        self.request_id = self.detail.get("request_id") or response.headers.get("X-Request-ID")
        self.code = self.detail.get("code")
        self.operation_id = self.detail.get("operation_id") or response.headers.get("X-Operation-ID")
        self.snapshot_id = self.detail.get("snapshot_id")
        self.effect = self.detail.get("effect")
        self.retry = self.detail.get("retry")
        self.capability = self.detail.get("capability")
        self.reason_code = self.detail.get("reason_code")
        self.intent = None
        self.method = None
        self.path = None
        super().__init__(self.detail.get("message", str(self.detail)))


class UnknownOutcomeError(httpx.RequestError):
    """A response was lost after a write could have reached the server."""

    status = None
    code = "OUTCOME_UNKNOWN"
    effect = "unknown"
    retry = "verify_original_intent"
    operation_id = None
    request_id = None

    def __init__(self, error, method, path, intent, *, response=None, headers=None):
        try:
            request = response.request if response is not None else error.request
        except RuntimeError:
            request = None
        super().__init__(f"{method} {path}: write outcome is unknown", request=request)
        self.method = method
        self.path = path
        self.intent = intent
        self.revision = (request.headers if request is not None else httpx.Headers(headers)).get("If-Match")
        self.location = None
        self.exec_id = None
        self.run_id = None
        self.connection_id = None
        self.execution_id = None
        self.detail = {"code": self.code, "effect": self.effect, "retry": self.retry, "message": str(self)}
        if response is None:
            return
        self.status = response.status_code
        self.request_id = response.headers.get("X-Request-ID")
        if not response.is_success:
            return
        location = response.headers.get("Location", "")
        receipt = _RECEIPT_LOCATION.fullmatch(location)
        if receipt is None:
            return
        self.location = location
        resource, receipt_id = receipt.groups()
        field = _RECEIPT_FIELDS[resource]
        setattr(self, field, receipt_id)
        self.detail[field] = receipt_id
        if resource == "operations":
            self.retry = "poll_operation"
            self.detail["retry"] = self.retry


class WaitTimeout(TimeoutError):
    """The local observation deadline expired."""

    def __init__(self, resource, resource_id):
        self.resource = resource
        self.resource_id = resource_id
        self.operation_id = resource_id if resource == "operation" else None
        super().__init__(f"timed out observing {resource} {resource_id}")


class WaitCancelled(Exception):
    """The local observation was cancelled."""

    def __init__(self, resource, resource_id):
        self.resource = resource
        self.resource_id = resource_id
        self.operation_id = resource_id if resource == "operation" else None
        super().__init__(f"stopped observing {resource} {resource_id}")


class OperationError(Exception):
    def __init__(self, operation):
        self.operation = operation
        self.operation_id = operation["operation_id"]
        self.state = operation["state"]
        self.effect = operation.get("effect")
        self.children = operation.get("children", [])
        self.result = operation.get("result")
        self.detail = operation.get("error") or {}
        self.code = self.detail.get("code") or {
            "partial": "OPERATION_PARTIAL",
            "unknown": "OUTCOME_UNKNOWN",
        }.get(self.effect, "OPERATION_" + self.state.upper())
        self.request_id = self.detail.get("request_id")
        self.retry = self.detail.get("retry")
        super().__init__(self.detail.get("message") or self.code)


class OperationPartialError(OperationError):
    pass


class OperationUnknownError(OperationError):
    pass


class OperationCancelledError(OperationError):
    pass


class ProcessError(Exception):
    def __init__(self, result):
        self.result = result
        self.task_id = result.get("id")
        self.exec_id = result.get("exec_id")
        self.state = result.get("state")
        self.exit_code = result.get("exit_code")
        self.signal = result.get("signal")
        super().__init__(f"process finished in state {self.state} with exit code {self.exit_code}")


def successful_operation(operation):
    state = operation["state"]
    effect = operation.get("effect")
    if effect == "unknown" or state == "recovery_required":
        raise OperationUnknownError(operation)
    if effect == "partial":
        raise OperationPartialError(operation)
    if state == "cancelled":
        raise OperationCancelledError(operation)
    if state != "succeeded":
        raise OperationError(operation)
    return operation


def successful_process(result):
    if result.get("exit_code") != 0 or result.get("state") not in {"done", "exited", "succeeded"}:
        raise ProcessError(result)
    return result
