"""Receipts that survive loss of the Guest self-delete response."""

from dataclasses import dataclass

from ._wire import Mutation
from .errors import PlatformError, UnknownOutcomeError
from .types import Operation


SELF_DELETE_PATH = "guest/self-delete"


@dataclass(frozen=True)
class GuestSelfDeleteIntent:
    """Retain these coordinates outside the Guest before calling delete_self."""

    machine_id: str
    control_epoch: str
    idempotency_key: str

    @property
    def mutation(self) -> Mutation:
        return Mutation(self.control_epoch, self.idempotency_key)


class GuestSelfDeleteUnknownError(UnknownOutcomeError):
    """Recover this intent through the authenticated management client."""

    def __init__(self, receipt: GuestSelfDeleteIntent, cause, response):
        self.receipt = receipt
        super().__init__(cause, "POST", SELF_DELETE_PATH, receipt.mutation, response=response)
        if isinstance(cause, PlatformError):
            self.operation_id = cause.operation_id
            self.request_id = cause.request_id
            if self.operation_id:
                self.retry = "poll_operation"
                self.detail.update(operation_id=self.operation_id, retry=self.retry)


def self_delete_response(response, receipt: GuestSelfDeleteIntent) -> Operation:
    op = response.json()
    if (response.status_code != 202 or not isinstance(op, dict) or op.get("machine_id") != receipt.machine_id
            or op.get("kind") != "delete" or not op.get("state") or not op.get("operation_id")
            or response.headers.get("Location") != f"/v1/operations/{op['operation_id']}"):
        raise ValueError("Guest relay returned an invalid self-delete receipt")
    return op


def self_delete_outcome_unknown(error: PlatformError) -> bool:
    return (error.effect == "unknown" or error.code == "OUTCOME_UNKNOWN"
            or error.status >= 500 and error.effect != "none")
