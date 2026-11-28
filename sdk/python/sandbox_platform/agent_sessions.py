"""Managed Agent Sessions for the sync and async control-plane clients."""

from __future__ import annotations

import asyncio
from time import monotonic, sleep
from typing import Literal, TypedDict
from urllib.parse import quote
from uuid import uuid4

import httpx

from .errors import PlatformError, UnknownOutcomeError, WaitCancelled, WaitTimeout


class AgentStart(TypedDict, total=False):
    harness: str
    model: str
    effort: str
    cwd: str
    account_id: str
    guest_account: bool
    instructions: str
    env: dict[str, str]
    request_id: str
    fork_operation_id: str
    source_session_id: str


class AgentSend(TypedDict, total=False):
    input: str
    when: Literal["now", "next"]
    request_id: str
    timeout_secs: int
    max_steps: int


class AgentSession(TypedDict, total=False):
    session_id: str
    request_id: str
    operation_id: str
    machine_id: str
    task_id: str
    state: str
    active_turn_id: str
    last_seq: int
    fork_operation_id: str
    source_session_id: str
    vm_capture_id: str
    source_device_id: str
    source_binding: Literal["bound", "unbound"]


class AgentMessage(TypedDict, total=False):
    message_id: str
    request_id: str
    delivery: Literal["started", "queued", "joined", "queued_fallback", "unknown"]
    queue_state: str
    target_turn_id: str
    error_code: str


class AgentTurn(TypedDict, total=False):
    turn_id: str
    finish_reason: Literal["done", "interrupted", "timeout", "max_steps", "max_tokens", "refused", "failed", "unknown"]
    last_reply: str
    usage: dict[str, int]


class AgentRunResult(TypedDict, total=False):
    session_id: str
    operation_id: str
    request_id: str
    turn: AgentTurn
    reply: str
    kept: bool
    close_error: str


class AgentEventGap(Exception):
    def __init__(self, resume_after_seq):
        self.resume_after_seq = resume_after_seq
        super().__init__(f"Agent events resume after sequence {resume_after_seq}")


def _path(ident):
    return "agents/" + quote(ident, safe="")


def _machine(ident):
    return "machines/" + quote(ident, safe="")


def _by_request(machine, request):
    return _machine(machine) + "/agents/by-request/" + quote(request, safe="")


def _request_path(session, request):
    return _path(session) + "/requests/" + quote(request, safe="")


def _turn_path(session, turn):
    return _path(session) + "/turns/" + quote(turn, safe="")


def _request_body(spec, options):
    intent = options.get("intent")
    return {**spec, "request_id": spec.get("request_id") or (intent.key if intent else str(uuid4()))}


def _unknown(error):
    return isinstance(error, UnknownOutcomeError) or isinstance(error, PlatformError) and (
        error.effect == "unknown" or error.code == "OUTCOME_UNKNOWN"
    )


def _retryable(error):
    return isinstance(error, httpx.TransportError) or isinstance(error, PlatformError) and (
        error.status >= 500 or error.code in ("SERVICE_NOT_READY", "OPERATION_IN_PROGRESS")
    )


def _target(message):
    if message.get("error_code") or message.get("queue_state") in ("discarded", "cancelled", "rejected"):
        raise RuntimeError(message.get("error_code") or "Agent message was " + message["queue_state"])
    return message.get("target_turn_id")


def _validate_run(machine_id, session_id, session, start):
    if session_id and start is not None:
        raise ValueError("A reused agent session cannot accept start settings")
    if not session_id and start is None:
        raise ValueError("Start settings are required for a new agent session")
    if session and session["machine_id"] != machine_id:
        raise ValueError("The session belongs to a different machine")


def _result(session, op, request, turn, kept):
    return AgentRunResult(
        session_id=session, operation_id=op, request_id=request, turn=turn,
        reply=turn.get("last_reply", ""), kept=kept,
    )


def _observe_events(page, after_seq, on_gap):
    if page.get("gap"):
        resume = page["resume_after_seq"]
        if not on_gap:
            raise AgentEventGap(resume)
        on_gap(resume)
        after_seq = resume
    for event in page["items"]:
        if event["seq"] > after_seq:
            after_seq = event["seq"]
            yield event


def _interrupt_target(turn_id, message_id):
    if bool(turn_id) == bool(message_id):
        raise ValueError("Select exactly one turn_id or message_id")
    return {"turn_id": turn_id} if turn_id else {"message_id": message_id}


class AgentSessionsResource:
    def __init__(self, client):
        self._client = client

    def list(self, machine_id, *, limit=100):
        return self._client.pages(_machine(machine_id) + "/agents", limit=limit)

    def harnesses(self, machine_id):
        return self._client.get(_machine(machine_id) + "/agent-harnesses")

    def get(self, session_id) -> AgentSession:
        return self._client.get(_path(session_id))

    def by_request(self, machine_id, request_id) -> AgentSession:
        return self._client.get(_by_request(machine_id, request_id))

    def start(self, machine_id, spec: AgentStart, **options):
        return self._client._machine_mutation(machine_id, "agents", _request_body(spec, options), **options)

    def branch(self, machine_id, source_session_id, fork_operation_id, *, spec: AgentStart | None = None, **options):
        """Start from the managed Session boundary carried by a completed Fork."""
        body = {**(spec or {}), "source_session_id": source_session_id, "fork_operation_id": fork_operation_id}
        return self.start(machine_id, body, **options)

    def send(self, session_id, spec: AgentSend, **options) -> AgentMessage:
        return self._client.mutate(_path(session_id) + "/messages", _request_body(spec, options), **options)

    def request(self, session_id, request_id) -> AgentMessage:
        return self._client.get(_request_path(session_id, request_id))

    def turn(self, session_id, turn_id) -> AgentTurn:
        return self._client.get(_turn_path(session_id, turn_id))

    def event_page(self, session_id, *, after_seq=0, limit=100):
        return self._client.get(_path(session_id) + "/events", after_seq=after_seq, limit=limit)

    def events(self, session_id, *, after_seq=0, follow=True, on_gap=None):
        """Observe Guest events. Closing observation leaves the agent running."""
        failures = 0
        while True:
            try:
                page = self.event_page(session_id, after_seq=after_seq)
            except Exception as error:
                if not follow or not _retryable(error) or failures >= 5:
                    raise
                failures += 1
                sleep(0.4)
                continue
            failures = 0
            yield from _observe_events(page, after_seq, on_gap)
            next_seq = page["next_after_seq"]
            if next_seq < after_seq:
                raise RuntimeError("Agent event cursor regressed")
            if page.get("complete") or not follow and next_seq == after_seq:
                return
            if next_seq == after_seq:
                sleep(0.4)
            after_seq = next_seq

    def interrupt(self, session_id, *, turn_id=None, message_id=None, **options) -> AgentSession:
        return self._client.mutate(_path(session_id) + "/interrupt", _interrupt_target(turn_id, message_id), **options)

    def respond(self, session_id, provider_request_id, response, **options) -> AgentSession:
        return self._client.mutate(_path(session_id) + "/respond", {
            "provider_request_id": provider_request_id, "response": response,
        }, **options)

    def close(self, session_id, *, when_done=False, **options) -> AgentSession:
        return self._client.mutate(_path(session_id) + "/close", {"when_done": when_done}, **options)

    def runs(self, machine_id=None, *, limit=100):
        filters = {} if machine_id is None else {"machine_id": machine_id}
        return self._client.pages("agent-runs", limit=limit, **filters)

    def wait(self, session_id, request_id, *, timeout=180, cancel_event=None) -> AgentTurn:
        deadline = monotonic() + timeout
        failures = 0
        while monotonic() < deadline:
            if cancel_event is not None and cancel_event.is_set():
                raise WaitCancelled("agent request", request_id)
            try:
                target = _target(self.request(session_id, request_id))
                turn = self.turn(session_id, target) if target else None
                if turn and turn.get("finish_reason"):
                    return turn
                failures = 0
            except Exception as error:
                if not _retryable(error) or failures >= 5:
                    raise
                failures += 1
            delay = max(0, min(0.35, deadline - monotonic()))
            if cancel_event is not None:
                cancel_event.wait(delay)
            else:
                sleep(delay)
        raise WaitTimeout("agent request", request_id)

    def run(self, machine_id, spec: AgentSend, *, session_id=None, start: AgentStart | None = None,
            keep=False, timeout=180, cancel_event=None, **options) -> AgentRunResult:
        _validate_run(machine_id, session_id, self.get(session_id) if session_id else None, start)
        session = session_id
        operation = None
        payload = _request_body(spec, {})
        request_id = payload["request_id"]
        try:
            if start is not None:
                config = _request_body(start, options)
                try:
                    operation = self.start(machine_id, config, **options)["operation_id"]
                except (UnknownOutcomeError, PlatformError) as error:
                    if not _unknown(error):
                        raise
                    try:
                        operation = error.operation_id or self.by_request(machine_id, config["request_id"])["operation_id"]
                    except Exception:
                        raise error
                session = self.by_request(machine_id, config["request_id"])["session_id"]
                self._client.wait_operation_success(operation, timeout=timeout, cancel_event=cancel_event)
            try:
                self.send(session, payload)
            except (UnknownOutcomeError, PlatformError) as error:
                if not _unknown(error):
                    raise
                try:
                    self.request(session, request_id)
                except Exception:
                    raise error
            turn = self.wait(session, request_id, timeout=timeout, cancel_event=cancel_event)
        except Exception as error:
            try:
                if session and not session_id:
                    self.close(session)
                elif session and isinstance(error, WaitCancelled):
                    message = self.request(session, request_id)
                    if message.get("message_id") and message.get("delivery") != "joined":
                        self.interrupt(session, message_id=message["message_id"])
            except Exception:
                pass
            raise
        result = _result(session, operation, request_id, turn, bool(keep or session_id))
        if not result["kept"]:
            try:
                self.close(session, when_done=True)
            except Exception as error:
                result.update(kept=True, close_error=str(error))
        return result


class AsyncAgentSessionsResource:
    def __init__(self, client):
        self._client = client

    def list(self, machine_id, *, limit=100):
        return self._client.pages(_machine(machine_id) + "/agents", limit=limit)

    async def harnesses(self, machine_id):
        return await self._client.get(_machine(machine_id) + "/agent-harnesses")

    async def get(self, session_id) -> AgentSession:
        return await self._client.get(_path(session_id))

    async def by_request(self, machine_id, request_id) -> AgentSession:
        return await self._client.get(_by_request(machine_id, request_id))

    async def start(self, machine_id, spec: AgentStart, **options):
        return await self._client._machine_mutation(machine_id, "agents", _request_body(spec, options), **options)

    async def branch(self, machine_id, source_session_id, fork_operation_id, *, spec: AgentStart | None = None, **options):
        """Start from the managed Session boundary carried by a completed Fork."""
        body = {**(spec or {}), "source_session_id": source_session_id, "fork_operation_id": fork_operation_id}
        return await self.start(machine_id, body, **options)

    async def send(self, session_id, spec: AgentSend, **options) -> AgentMessage:
        return await self._client.mutate(_path(session_id) + "/messages", _request_body(spec, options), **options)

    async def request(self, session_id, request_id) -> AgentMessage:
        return await self._client.get(_request_path(session_id, request_id))

    async def turn(self, session_id, turn_id) -> AgentTurn:
        return await self._client.get(_turn_path(session_id, turn_id))

    async def event_page(self, session_id, *, after_seq=0, limit=100):
        return await self._client.get(_path(session_id) + "/events", after_seq=after_seq, limit=limit)

    async def events(self, session_id, *, after_seq=0, follow=True, on_gap=None):
        failures = 0
        while True:
            try:
                page = await self.event_page(session_id, after_seq=after_seq)
            except Exception as error:
                if not follow or not _retryable(error) or failures >= 5:
                    raise
                failures += 1
                await asyncio.sleep(0.4)
                continue
            failures = 0
            for event in _observe_events(page, after_seq, on_gap):
                yield event
            next_seq = page["next_after_seq"]
            if next_seq < after_seq:
                raise RuntimeError("Agent event cursor regressed")
            if page.get("complete") or not follow and next_seq == after_seq:
                return
            if next_seq == after_seq:
                await asyncio.sleep(0.4)
            after_seq = next_seq

    async def interrupt(self, session_id, *, turn_id=None, message_id=None, **options) -> AgentSession:
        return await self._client.mutate(_path(session_id) + "/interrupt", _interrupt_target(turn_id, message_id), **options)

    async def respond(self, session_id, provider_request_id, response, **options) -> AgentSession:
        return await self._client.mutate(_path(session_id) + "/respond", {
            "provider_request_id": provider_request_id, "response": response,
        }, **options)

    async def close(self, session_id, *, when_done=False, **options) -> AgentSession:
        return await self._client.mutate(_path(session_id) + "/close", {"when_done": when_done}, **options)

    def runs(self, machine_id=None, *, limit=100):
        filters = {} if machine_id is None else {"machine_id": machine_id}
        return self._client.pages("agent-runs", limit=limit, **filters)

    async def wait(self, session_id, request_id, *, timeout=180, cancel_event=None) -> AgentTurn:
        deadline = monotonic() + timeout
        failures = 0
        while monotonic() < deadline:
            if cancel_event is not None and cancel_event.is_set():
                raise WaitCancelled("agent request", request_id)
            try:
                target = _target(await self.request(session_id, request_id))
                turn = await self.turn(session_id, target) if target else None
                if turn and turn.get("finish_reason"):
                    return turn
                failures = 0
            except Exception as error:
                if not _retryable(error) or failures >= 5:
                    raise
                failures += 1
            await asyncio.sleep(max(0, min(0.35, deadline - monotonic())))
        raise WaitTimeout("agent request", request_id)

    async def run(self, machine_id, spec: AgentSend, *, session_id=None, start: AgentStart | None = None,
                  keep=False, timeout=180, cancel_event=None, **options) -> AgentRunResult:
        _validate_run(machine_id, session_id, await self.get(session_id) if session_id else None, start)
        session = session_id
        operation = None
        payload = _request_body(spec, {})
        request_id = payload["request_id"]
        try:
            if start is not None:
                config = _request_body(start, options)
                try:
                    operation = (await self.start(machine_id, config, **options))["operation_id"]
                except (UnknownOutcomeError, PlatformError) as error:
                    if not _unknown(error):
                        raise
                    try:
                        operation = error.operation_id or (await self.by_request(machine_id, config["request_id"]))["operation_id"]
                    except Exception:
                        raise error
                session = (await self.by_request(machine_id, config["request_id"]))["session_id"]
                await self._client.wait_operation_success(operation, timeout=timeout, cancel_event=cancel_event)
            try:
                await self.send(session, payload)
            except (UnknownOutcomeError, PlatformError) as error:
                if not _unknown(error):
                    raise
                try:
                    await self.request(session, request_id)
                except Exception:
                    raise error
            turn = await self.wait(session, request_id, timeout=timeout, cancel_event=cancel_event)
        except (Exception, asyncio.CancelledError) as error:
            try:
                if session and not session_id:
                    await asyncio.wait_for(self.close(session), 5)
                elif session and isinstance(error, (WaitCancelled, asyncio.CancelledError)):
                    message = await asyncio.wait_for(self.request(session, request_id), 5)
                    if message.get("message_id") and message.get("delivery") != "joined":
                        await asyncio.wait_for(self.interrupt(session, message_id=message["message_id"]), 5)
            except (Exception, asyncio.CancelledError):
                pass
            raise
        result = _result(session, operation, request_id, turn, bool(keep or session_id))
        if not result["kept"]:
            try:
                await self.close(session, when_done=True)
            except Exception as error:
                result.update(kept=True, close_error=str(error))
        return result
