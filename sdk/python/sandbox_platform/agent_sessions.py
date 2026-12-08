"""Managed Agent Sessions for the sync and async control-plane clients."""

from __future__ import annotations

import asyncio
import json
from inspect import isawaitable
from contextlib import aclosing, closing
from datetime import datetime
from time import monotonic, sleep
from typing import Literal, TypedDict
from urllib.parse import quote
from uuid import uuid4

import httpx

from ._wire import cancellable
from .errors import PlatformError, UnknownOutcomeError, WaitCancelled, WaitTimeout

_EVENT_STREAM = "application/x-ndjson"
_CLOSED = {"closed", "failed", "not_adopted"}
AgentFinishReason = Literal["done", "interrupted", "timeout", "max_steps", "max_tokens", "refused", "failed", "unknown"]


class AgentStart(TypedDict, total=False):
    harness: str
    model: str
    effort: str
    cwd: str
    account_id: str
    guest_account: bool
    instructions: str
    max_steps: int
    idle_reclaim: bool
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
    error_code: str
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
    finish_reason: AgentFinishReason
    last_reply: str
    usage: dict[str, int]


class AgentRunResult(TypedDict, total=False):
    session_id: str
    operation_id: str
    request_id: str
    turn: AgentTurn
    reason: AgentFinishReason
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


def _run_time_left(deadline, cancel_event, request_id):
    if cancel_event is not None and cancel_event.is_set():
        raise WaitCancelled("agent request", request_id)
    remaining = deadline - monotonic()
    if remaining <= 0:
        raise WaitTimeout("agent request", request_id)
    return remaining


def _validate_run(machine_id, session_id, session, start):
    if session_id and start is not None:
        raise ValueError("A reused agent session cannot accept start settings")
    if not session_id and start is None:
        raise ValueError("Start settings are required for a new agent session")
    if session and session["machine_id"] != machine_id:
        raise ValueError("The session belongs to a different machine")
    if session:
        _check_session_state(session)


def _check_session_state(session):
    if session.get("state") in _CLOSED:
        raise RuntimeError(session.get("error_code") or f"Agent session is {session['state']}")


def _start_ready(session, operation):
    if not session.get("session_id") or session.get("operation_id") != operation:
        raise RuntimeError("Agent start returned a different session receipt")
    _check_session_state(session)
    return session.get("state") in ("idle", "running")


def _result(session, op, request, turn, kept):
    return AgentRunResult(
        session_id=session, operation_id=op, request_id=request, turn=turn,
        reason=turn.get("finish_reason", "unknown"), reply=turn.get("last_reply", ""), kept=kept,
    )


class _AgentEventStreamError(PlatformError):
    def __init__(self, detail):
        super().__init__(httpx.Response(detail["status"], json={"error": detail}))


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


AgentLoginProvider = Literal["codex", "claude", "claude-code", "antigravity"]


def _login_provider(provider):
    return "claude-code" if provider == "claude" else provider


def _login_path(provider, action=""):
    return "agent-accounts/" + quote(_login_provider(provider), safe="") + action


def _login_account_path(provider, account_id, action=""):
    return _login_path(provider, "/" + quote(account_id, safe="") + action)


def _login_complete_payload(base, *, label=None, account_id=None, auto_sync=None, set_default=None):
    body = dict(base)
    if label is not None:
        body["label"] = label
    if account_id is not None:
        body["account_id"] = account_id
    if auto_sync is not None:
        body["auto_sync"] = bool(auto_sync)
    if set_default is not None:
        body["set_default"] = bool(set_default)
    return body


def _login_deploy_payload(*, machine_id=None, machine_ids=None, all_machines=False, assign=None):
    body = {}
    if machine_id is not None:
        body["machine_id"] = machine_id
    if machine_ids is not None:
        body["machine_ids"] = list(machine_ids)
    if all_machines:
        body["all_machines"] = True
    if assign is not None:
        body["assign"] = bool(assign)
    return body


def _machine_assign_payload(*, account_id=None, mode=None, sync=True):
    resolved_mode = mode or ("account" if account_id else "default")
    body = {"mode": resolved_mode, "sync": bool(sync)}
    if account_id is not None:
        body["account_id"] = account_id
    return body


def _login_status(accounts, provider):
    for account in accounts["items"]:
        if account["provider"] == _login_provider(provider):
            return account
    raise ValueError("Unknown Agent subscription provider: " + provider)


def _login_wait_delay(state, remaining):
    return max(0, min(remaining, max(1, state.get("interval", 1))))


def _interrupt_target(turn_id, message_id, clear_queue):
    if sum(map(bool, (turn_id, message_id, clear_queue))) > 1:
        raise ValueError("Select one of turn_id, message_id or clear_queue")
    if turn_id:
        return {"turn_id": turn_id}
    if message_id:
        return {"message_id": message_id}
    return {"clear_queue": True} if clear_queue else {}


class AgentSessionsResource:
    def __init__(self, client):
        self._client = client

    def start_login(self, provider: AgentLoginProvider, *, method=None, label=None, account_id=None, **options):
        """Start a Codex device flow or a browser authorization-code flow."""
        method = method or ("device_code" if provider == "codex" else "oauth_pkce")
        body = {"method": method}
        if label is not None:
            body["label"] = label
        if account_id is not None:
            body["account_id"] = account_id
        return self._client.mutate(_login_path(provider, "/start"), body, **options)

    def list_logins(self):
        """List all coding agent subscription providers and their connected accounts."""
        return self._client.get("agent-accounts")

    def get_login(self, provider: AgentLoginProvider):
        return _login_status(self._client.get("agent-accounts"), provider)

    def complete_login(self, provider: AgentLoginProvider, flow_id, code, *, label=None, account_id=None, auto_sync=None, set_default=None, **options):
        """Submit the code or callback URL returned by browser authorization."""
        body = _login_complete_payload({"flow_id": flow_id, "code": code}, label=label, account_id=account_id, auto_sync=auto_sync, set_default=set_default)
        return self._client.mutate(_login_path(provider, "/complete"), body, **options)

    def import_login(self, provider: AgentLoginProvider, *, credentials_json=None, setup_token=None, account_email=None, label=None, account_id=None, auto_sync=None, set_default=None, **options):
        """Import credential JSON or a Claude setup token as a new account or in-place replacement."""
        if setup_token is not None:
            base = {"method": "setup_token", "setup_token": setup_token}
            if account_email is not None:
                base["account_email"] = account_email
        else:
            base = {"method": "import", "credentials_json": credentials_json}
        body = _login_complete_payload(base, label=label, account_id=account_id, auto_sync=auto_sync, set_default=set_default)
        return self._client.mutate(_login_path(provider, "/complete"), body, **options)

    def wait_for_login(self, provider: Literal["codex"], flow_id, *, timeout=900, cancel_event=None, label=None, account_id=None, auto_sync=None, set_default=None, **options):
        if provider != "codex":
            raise ValueError("Device authorization wait is only available for Codex")
        payload = _login_complete_payload({"flow_id": flow_id}, label=label, account_id=account_id, auto_sync=auto_sync, set_default=set_default)
        deadline = monotonic() + timeout
        while monotonic() < deadline:
            if cancel_event is not None and cancel_event.is_set():
                raise WaitCancelled("agent login", flow_id)
            state = self._client.mutate(_login_path(provider, "/poll"), payload, **options)
            if state.get("status") != "pending":
                return state
            delay = _login_wait_delay(state, deadline - monotonic())
            (cancel_event.wait if cancel_event is not None else sleep)(delay)
        raise WaitTimeout("agent login", flow_id)

    def update_login(self, provider: AgentLoginProvider, *, auto_sync=None, default_account_id=None, **options):
        """Update provider-level auto-sync or default account."""
        body = {}
        if auto_sync is not None:
            body["auto_sync"] = bool(auto_sync)
        if default_account_id is not None:
            body["default_account_id"] = default_account_id
        return self._client.mutate(_login_path(provider), body, method="PATCH", **options)

    def update_login_account(self, provider: AgentLoginProvider, account_id, *, label=None, is_default=None, **options):
        """Rename an account or mark it as the default for its provider."""
        body = {}
        if label is not None:
            body["label"] = label
        if is_default is not None:
            body["is_default"] = bool(is_default)
        return self._client.mutate(_login_account_path(provider, account_id), body, method="PATCH", **options)

    def deploy_login_account(self, provider: AgentLoginProvider, account_id, *, machine_id=None, machine_ids=None, all_machines=False, assign=None, **options):
        """Deploy (and optionally bind/replace) a specific account onto private machines."""
        body = _login_deploy_payload(machine_id=machine_id, machine_ids=machine_ids, all_machines=all_machines, assign=assign)
        return self._client.mutate(_login_account_path(provider, account_id, "/sync"), body, **options)

    def logout(self, provider: AgentLoginProvider, *, account_id=None, **options):
        target = _login_account_path(provider, account_id) if account_id else _login_path(provider)
        return self._client.mutate(target, {}, method="DELETE", **options)

    def get_machine_auth(self, machine_id):
        """Get coding agent subscription assignments and sync status for a machine."""
        return self._client.get(_machine(machine_id) + "/agent-auth")

    def assign_machine_auth(self, machine_id, provider: AgentLoginProvider, *, account_id=None, mode=None, sync=True, **options):
        """Assign, replace, reset to default, or disable a provider's account on a machine."""
        endpoint = _machine(machine_id) + "/agent-auth/" + quote(_login_provider(provider), safe="")
        return self._client.mutate(endpoint, _machine_assign_payload(account_id=account_id, mode=mode, sync=sync), method="PUT", **options)

    def sync_machine_auth(self, machine_id, *, provider: AgentLoginProvider | None = None, account_id=None, **options):
        """Sync coding agent credentials to a machine (optionally replacing with account_id)."""
        body = {}
        if provider is not None:
            body["provider"] = _login_provider(provider)
        if account_id is not None:
            body["account_id"] = account_id
        return self._client.mutate(_machine(machine_id) + "/agent-auth/sync", body, **options)

    def list(self, machine_id, *, limit=100):
        return self._client.pages(_machine(machine_id) + "/agents", limit=limit)

    def harnesses(self, machine_id):
        return self._client.get(_machine(machine_id) + "/agent-harnesses")

    def get(self, session_id) -> AgentSession:
        return self._client.get(_path(session_id))

    def by_request(self, machine_id, request_id) -> AgentSession:
        return self._client.get(_by_request(machine_id, request_id))

    def start_operation(self, machine_id, spec: AgentStart, **options):
        """Submit the durable start operation and return its receipt immediately."""
        return self._client._machine_mutation(machine_id, "agents", _request_body(spec, options), **options)

    def start(self, machine_id, spec: AgentStart, *, timeout=180, cancel_event=None, **options) -> AgentSession:
        """Start a session and wait until it can receive its first message."""
        config = _request_body(spec, options)
        request_id = config["request_id"]
        if cancel_event is not None and cancel_event.is_set():
            raise WaitCancelled("agent session", request_id)
        try:
            operation = self.start_operation(machine_id, config, **options).get("operation_id")
        except (UnknownOutcomeError, PlatformError) as error:
            if not _unknown(error):
                raise
            try:
                operation = error.operation_id or self.by_request(machine_id, request_id).get("operation_id")
            except Exception:
                raise error
            if not operation:
                raise error
        if not operation:
            raise RuntimeError("Agent start returned no operation receipt")
        deadline = monotonic() + timeout
        self._client.wait_operation_success(operation, timeout=timeout, cancel_event=cancel_event)
        while monotonic() < deadline:
            if cancel_event is not None and cancel_event.is_set():
                raise WaitCancelled("agent session", request_id)
            session = self.by_request(machine_id, request_id)
            if _start_ready(session, operation):
                return session
            (cancel_event.wait if cancel_event is not None else sleep)(max(0, min(0.35, deadline - monotonic())))
        raise WaitTimeout("agent session", request_id)

    def branch(self, machine_id, source_session_id, fork_operation_id, *, spec: AgentStart | None = None, **options):
        """Start from the managed Session boundary carried by a completed Fork."""
        body = {**(spec or {}), "source_session_id": source_session_id, "fork_operation_id": fork_operation_id}
        return self.start_operation(machine_id, body, **options)

    def send(self, session_id, spec: AgentSend, **options) -> AgentMessage:
        payload = _request_body(spec, options)
        try:
            return self._client.mutate(_path(session_id) + "/messages", payload, **options)
        except (UnknownOutcomeError, PlatformError) as error:
            if not _unknown(error):
                raise
            try:
                return self.request(session_id, payload["request_id"])
            except Exception:
                raise error

    def request(self, session_id, request_id) -> AgentMessage:
        return self._client.get(_request_path(session_id, request_id))

    def turn(self, session_id, turn_id) -> AgentTurn:
        return self._client.get(_turn_path(session_id, turn_id))

    def event_page(self, session_id, *, after_seq=0, limit=100):
        return self._client.get(_path(session_id) + "/events", after_seq=after_seq, limit=limit)

    def watch(self, session_id, *, after_seq=0, on_gap=None):
        return self.events(session_id, after_seq=after_seq, follow=True, on_gap=on_gap)

    def _event_pages(self, session_id, after_seq, follow, timeout=None):
        if not follow:
            yield self.event_page(session_id, after_seq=after_seq)
            return
        options = {} if timeout is None else {"timeout": timeout}
        with self._client._stream(_path(session_id) + "/events", params={"after_seq": after_seq},
                                  headers={"Accept": _EVENT_STREAM}, **options) as response:
            if response.headers.get("Content-Type") != _EVENT_STREAM:
                yield json.loads(response.read())
                return
            for line in response.iter_lines():
                if line:
                    yield json.loads(line)
            raise httpx.ReadError("Agent event stream closed before completion")

    def events(self, session_id, *, after_seq=0, follow=True, on_gap=None):
        """Observe Guest events, reconnecting after the last delivered sequence."""
        return self._events(session_id, after_seq, follow, on_gap)

    def _events(self, session_id, after_seq, follow, on_gap, check=None):
        failures = 0
        while True:
            initial = after_seq
            timeout = check() if check else None
            try:
                with closing(self._event_pages(session_id, after_seq, follow, timeout)) as pages:
                    for page in pages:
                        if check:
                            check()
                        if error := page.get("error"):
                            raise _AgentEventStreamError(error)
                        if page["next_after_seq"] > after_seq:
                            failures = 0
                        yield from _observe_events(page, after_seq, on_gap)
                        next_seq = page["next_after_seq"]
                        if next_seq < after_seq:
                            raise RuntimeError("Agent event cursor regressed")
                        after_seq = next_seq
                        if page.get("complete"):
                            return
            except Exception as error:
                if check:
                    check()
                if isinstance(error, _AgentEventStreamError) or not follow or not _retryable(error) or failures >= 5:
                    raise
                failures += 1
            if not follow and after_seq == initial:
                return
            if follow and after_seq == initial:
                sleep(min(0.4, check()) if check else 0.4)

    def interrupt(self, session_id, *, turn_id=None, message_id=None, clear_queue=False, **options) -> AgentSession:
        return self._client.mutate(_path(session_id) + "/interrupt", _interrupt_target(turn_id, message_id, clear_queue), **options)

    def respond(self, session_id, provider_request_id, response, **options) -> AgentSession:
        return self._client.mutate(_path(session_id) + "/respond", {
            "provider_request_id": provider_request_id, "response": response,
        }, **options)

    def close(self, session_id, *, when_done=False, **options) -> AgentSession:
        return self._client.mutate(_path(session_id) + "/close", {"when_done": when_done}, **options)

    def runs(self, machine_id=None, *, session_id=None, since: datetime | str | None = None, limit=100):
        """Read retained runs, optionally starting at or after an RFC3339 timestamp."""
        if isinstance(since, datetime):
            since = since.isoformat()
        filters = {key: value for key, value in (("machine_id", machine_id), ("session_id", session_id), ("since", since))
                   if value is not None}
        return self._client.pages("agent-runs", limit=limit, **filters)

    def history(self, machine_id=None, *, session_id=None, since: datetime | str | None = None, limit=100):
        return self.runs(machine_id, session_id=session_id, since=since, limit=limit)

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

    def _wait_with_events(self, session, sent, after_seq, timeout, cancel_event, on_event):
        request_id = sent["request_id"]
        deadline = monotonic() + timeout

        def check():
            return _run_time_left(deadline, cancel_event, request_id)

        target = _target(sent)
        while not target:
            check()
            target = _target(self.request(session, request_id))
            if not target:
                (cancel_event.wait if cancel_event is not None else sleep)(min(0.35, check()))
        before = self.turn(session, target)
        with closing(self._events(session, after_seq, not before.get("finish_reason"), None, check)) as events:
            for event in events:
                if event.get("turn_id") == target:
                    on_event(event)
                    check()
                    if event["type"] == "turn.finished":
                        break
        turn = before if before.get("finish_reason") else self.turn(session, target)
        if not turn.get("finish_reason"):
            raise RuntimeError("Agent event stream ended before the turn completed")
        return turn

    def run(self, machine_id, spec: AgentSend, *, session_id=None, start: AgentStart | None = None,
            keep=False, timeout=180, cancel_event=None, on_event=None, **options) -> AgentRunResult:
        """Run an Agent turn and optionally call on_event with each event for that turn."""
        current = self.get(session_id) if session_id else None
        _validate_run(machine_id, session_id, current, start)
        after_seq = (current or {}).get("last_seq", 0)
        session = session_id
        operation = None
        close = not session_id and not keep
        config = _request_body(start, options) if start is not None else None
        payload = _request_body(spec, {})
        request_id = payload["request_id"]
        try:
            if config is not None:
                started = self.start(machine_id, config, timeout=timeout, cancel_event=cancel_event, **options)
                session, operation = started["session_id"], started["operation_id"]
                after_seq = started.get("last_seq", 0)
            if cancel_event is not None and cancel_event.is_set():
                raise WaitCancelled("agent request", request_id)
            sent = self.send(session, payload)
            if on_event is None:
                turn = self.wait(session, request_id, timeout=timeout, cancel_event=cancel_event)
            else:
                turn = self._wait_with_events(session, sent, after_seq, timeout, cancel_event, on_event)
        except Exception as error:
            try:
                if close and not session and config is not None:
                    session = self.by_request(machine_id, config["request_id"])["session_id"]
                if session and close:
                    self.close(session)
                elif session and isinstance(error, WaitCancelled):
                    message = self.request(session, request_id)
                    if message.get("message_id") and message.get("delivery") != "joined":
                        self.interrupt(session, message_id=message["message_id"])
            except Exception:
                pass
            raise
        result = _result(session, operation, request_id, turn, not close)
        if not result["kept"]:
            try:
                self.close(session, when_done=True)
            except Exception as error:
                result.update(kept=True, close_error=str(error))
        return result


class AsyncAgentSessionsResource:
    def __init__(self, client):
        self._client = client

    async def start_login(self, provider: AgentLoginProvider, *, method=None, label=None, account_id=None, **options):
        """Start a Codex device flow or a browser authorization-code flow."""
        method = method or ("device_code" if provider == "codex" else "oauth_pkce")
        body = {"method": method}
        if label is not None:
            body["label"] = label
        if account_id is not None:
            body["account_id"] = account_id
        return await self._client.mutate(_login_path(provider, "/start"), body, **options)

    async def list_logins(self):
        """List all coding agent subscription providers and their connected accounts."""
        return await self._client.get("agent-accounts")

    async def get_login(self, provider: AgentLoginProvider):
        return _login_status(await self._client.get("agent-accounts"), provider)

    async def complete_login(self, provider: AgentLoginProvider, flow_id, code, *, label=None, account_id=None, auto_sync=None, set_default=None, **options):
        """Submit the code or callback URL returned by browser authorization."""
        body = _login_complete_payload({"flow_id": flow_id, "code": code}, label=label, account_id=account_id, auto_sync=auto_sync, set_default=set_default)
        return await self._client.mutate(_login_path(provider, "/complete"), body, **options)

    async def import_login(self, provider: AgentLoginProvider, *, credentials_json=None, setup_token=None, account_email=None, label=None, account_id=None, auto_sync=None, set_default=None, **options):
        """Import credential JSON or a Claude setup token as a new account or in-place replacement."""
        if setup_token is not None:
            base = {"method": "setup_token", "setup_token": setup_token}
            if account_email is not None:
                base["account_email"] = account_email
        else:
            base = {"method": "import", "credentials_json": credentials_json}
        body = _login_complete_payload(base, label=label, account_id=account_id, auto_sync=auto_sync, set_default=set_default)
        return await self._client.mutate(_login_path(provider, "/complete"), body, **options)

    async def wait_for_login(self, provider: Literal["codex"], flow_id, *, timeout=900, cancel_event=None, label=None, account_id=None, auto_sync=None, set_default=None, **options):
        if provider != "codex":
            raise ValueError("Device authorization wait is only available for Codex")
        payload = _login_complete_payload({"flow_id": flow_id}, label=label, account_id=account_id, auto_sync=auto_sync, set_default=set_default)

        async def poll():
            while True:
                state = await self._client.mutate(_login_path(provider, "/poll"), payload, **options)
                if state.get("status") != "pending":
                    return state
                await asyncio.sleep(_login_wait_delay(state, timeout))

        try:
            return await asyncio.wait_for(cancellable(poll(), cancel_event, "agent login", flow_id), timeout)
        except asyncio.TimeoutError as error:
            raise WaitTimeout("agent login", flow_id) from error

    async def update_login(self, provider: AgentLoginProvider, *, auto_sync=None, default_account_id=None, **options):
        """Update provider-level auto-sync or default account."""
        body = {}
        if auto_sync is not None:
            body["auto_sync"] = bool(auto_sync)
        if default_account_id is not None:
            body["default_account_id"] = default_account_id
        return await self._client.mutate(_login_path(provider), body, method="PATCH", **options)

    async def update_login_account(self, provider: AgentLoginProvider, account_id, *, label=None, is_default=None, **options):
        """Rename an account or mark it as the default for its provider."""
        body = {}
        if label is not None:
            body["label"] = label
        if is_default is not None:
            body["is_default"] = bool(is_default)
        return await self._client.mutate(_login_account_path(provider, account_id), body, method="PATCH", **options)

    async def deploy_login_account(self, provider: AgentLoginProvider, account_id, *, machine_id=None, machine_ids=None, all_machines=False, assign=None, **options):
        """Deploy (and optionally bind/replace) a specific account onto private machines."""
        body = _login_deploy_payload(machine_id=machine_id, machine_ids=machine_ids, all_machines=all_machines, assign=assign)
        return await self._client.mutate(_login_account_path(provider, account_id, "/sync"), body, **options)

    async def logout(self, provider: AgentLoginProvider, *, account_id=None, **options):
        target = _login_account_path(provider, account_id) if account_id else _login_path(provider)
        return await self._client.mutate(target, {}, method="DELETE", **options)

    async def get_machine_auth(self, machine_id):
        """Get coding agent subscription assignments and sync status for a machine."""
        return await self._client.get(_machine(machine_id) + "/agent-auth")

    async def assign_machine_auth(self, machine_id, provider: AgentLoginProvider, *, account_id=None, mode=None, sync=True, **options):
        """Assign, replace, reset to default, or disable a provider's account on a machine."""
        endpoint = _machine(machine_id) + "/agent-auth/" + quote(_login_provider(provider), safe="")
        return await self._client.mutate(endpoint, _machine_assign_payload(account_id=account_id, mode=mode, sync=sync), method="PUT", **options)

    async def sync_machine_auth(self, machine_id, *, provider: AgentLoginProvider | None = None, account_id=None, **options):
        """Sync coding agent credentials to a machine (optionally replacing with account_id)."""
        body = {}
        if provider is not None:
            body["provider"] = _login_provider(provider)
        if account_id is not None:
            body["account_id"] = account_id
        return await self._client.mutate(_machine(machine_id) + "/agent-auth/sync", body, **options)

    def list(self, machine_id, *, limit=100):
        return self._client.pages(_machine(machine_id) + "/agents", limit=limit)

    async def harnesses(self, machine_id):
        return await self._client.get(_machine(machine_id) + "/agent-harnesses")

    async def get(self, session_id) -> AgentSession:
        return await self._client.get(_path(session_id))

    async def by_request(self, machine_id, request_id) -> AgentSession:
        return await self._client.get(_by_request(machine_id, request_id))

    async def start_operation(self, machine_id, spec: AgentStart, **options):
        """Submit the durable start operation and return its receipt immediately."""
        return await self._client._machine_mutation(machine_id, "agents", _request_body(spec, options), **options)

    async def start(self, machine_id, spec: AgentStart, *, timeout=180, cancel_event=None, **options) -> AgentSession:
        """Start a session and wait until it can receive its first message."""
        config = _request_body(spec, options)
        request_id = config["request_id"]
        if cancel_event is not None and cancel_event.is_set():
            raise WaitCancelled("agent session", request_id)
        try:
            operation = (await self.start_operation(machine_id, config, **options)).get("operation_id")
        except (UnknownOutcomeError, PlatformError) as error:
            if not _unknown(error):
                raise
            try:
                operation = error.operation_id or (await self.by_request(machine_id, request_id)).get("operation_id")
            except Exception:
                raise error
            if not operation:
                raise error
        if not operation:
            raise RuntimeError("Agent start returned no operation receipt")
        deadline = monotonic() + timeout
        await self._client.wait_operation_success(operation, timeout=timeout, cancel_event=cancel_event)
        while monotonic() < deadline:
            if cancel_event is not None and cancel_event.is_set():
                raise WaitCancelled("agent session", request_id)
            session = await self.by_request(machine_id, request_id)
            if _start_ready(session, operation):
                return session
            await asyncio.sleep(max(0, min(0.35, deadline - monotonic())))
        raise WaitTimeout("agent session", request_id)

    async def branch(self, machine_id, source_session_id, fork_operation_id, *, spec: AgentStart | None = None, **options):
        """Start from the managed Session boundary carried by a completed Fork."""
        body = {**(spec or {}), "source_session_id": source_session_id, "fork_operation_id": fork_operation_id}
        return await self.start_operation(machine_id, body, **options)

    async def send(self, session_id, spec: AgentSend, **options) -> AgentMessage:
        payload = _request_body(spec, options)
        try:
            return await self._client.mutate(_path(session_id) + "/messages", payload, **options)
        except (UnknownOutcomeError, PlatformError) as error:
            if not _unknown(error):
                raise
            try:
                return await self.request(session_id, payload["request_id"])
            except Exception:
                raise error

    async def request(self, session_id, request_id) -> AgentMessage:
        return await self._client.get(_request_path(session_id, request_id))

    async def turn(self, session_id, turn_id) -> AgentTurn:
        return await self._client.get(_turn_path(session_id, turn_id))

    async def event_page(self, session_id, *, after_seq=0, limit=100):
        return await self._client.get(_path(session_id) + "/events", after_seq=after_seq, limit=limit)

    def watch(self, session_id, *, after_seq=0, on_gap=None):
        return self.events(session_id, after_seq=after_seq, follow=True, on_gap=on_gap)

    async def _event_pages(self, session_id, after_seq, follow):
        if not follow:
            yield await self.event_page(session_id, after_seq=after_seq)
            return
        async with self._client._stream(_path(session_id) + "/events", params={"after_seq": after_seq},
                                        headers={"Accept": _EVENT_STREAM}) as response:
            if response.headers.get("Content-Type") != _EVENT_STREAM:
                yield json.loads(await response.aread())
                return
            async for line in response.aiter_lines():
                if line:
                    yield json.loads(line)
            raise httpx.ReadError("Agent event stream closed before completion")

    async def events(self, session_id, *, after_seq=0, follow=True, on_gap=None):
        """Observe Guest events, reconnecting after the last delivered sequence."""
        failures = 0
        while True:
            initial = after_seq
            try:
                async with aclosing(self._event_pages(session_id, after_seq, follow)) as pages:
                    async for page in pages:
                        if error := page.get("error"):
                            raise _AgentEventStreamError(error)
                        if page["next_after_seq"] > after_seq:
                            failures = 0
                        for event in _observe_events(page, after_seq, on_gap):
                            yield event
                        next_seq = page["next_after_seq"]
                        if next_seq < after_seq:
                            raise RuntimeError("Agent event cursor regressed")
                        after_seq = next_seq
                        if page.get("complete"):
                            return
            except Exception as error:
                if isinstance(error, _AgentEventStreamError) or not follow or not _retryable(error) or failures >= 5:
                    raise
                failures += 1
            if not follow and after_seq == initial:
                return
            if follow and after_seq == initial:
                await asyncio.sleep(0.4)

    async def interrupt(self, session_id, *, turn_id=None, message_id=None, clear_queue=False, **options) -> AgentSession:
        return await self._client.mutate(_path(session_id) + "/interrupt", _interrupt_target(turn_id, message_id, clear_queue), **options)

    async def respond(self, session_id, provider_request_id, response, **options) -> AgentSession:
        return await self._client.mutate(_path(session_id) + "/respond", {
            "provider_request_id": provider_request_id, "response": response,
        }, **options)

    async def close(self, session_id, *, when_done=False, **options) -> AgentSession:
        return await self._client.mutate(_path(session_id) + "/close", {"when_done": when_done}, **options)

    def runs(self, machine_id=None, *, session_id=None, since: datetime | str | None = None, limit=100):
        """Read retained runs, optionally starting at or after an RFC3339 timestamp."""
        if isinstance(since, datetime):
            since = since.isoformat()
        filters = {key: value for key, value in (("machine_id", machine_id), ("session_id", session_id), ("since", since))
                   if value is not None}
        return self._client.pages("agent-runs", limit=limit, **filters)

    def history(self, machine_id=None, *, session_id=None, since: datetime | str | None = None, limit=100):
        return self.runs(machine_id, session_id=session_id, since=since, limit=limit)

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

    async def _wait_with_events(self, session, sent, after_seq, timeout, cancel_event, on_event):
        request_id = sent["request_id"]

        async def read():
            target = _target(sent)
            while not target:
                target = _target(await self.request(session, request_id))
                if not target:
                    await asyncio.sleep(0.35)
            before = await self.turn(session, target)
            async with aclosing(self.events(session, after_seq=after_seq, follow=not before.get("finish_reason"))) as events:
                async for event in events:
                    if event.get("turn_id") == target:
                        value = on_event(event)
                        if isawaitable(value):
                            await value
                        if event["type"] == "turn.finished":
                            break
            turn = before if before.get("finish_reason") else await self.turn(session, target)
            if not turn.get("finish_reason"):
                raise RuntimeError("Agent event stream ended before the turn completed")
            return turn

        try:
            return await asyncio.wait_for(cancellable(read(), cancel_event, "agent request", request_id), timeout)
        except asyncio.TimeoutError as error:
            raise WaitTimeout("agent request", request_id) from error

    async def run(self, machine_id, spec: AgentSend, *, session_id=None, start: AgentStart | None = None,
                  keep=False, timeout=180, cancel_event=None, on_event=None, **options) -> AgentRunResult:
        """Run an Agent turn and optionally call or await on_event for each event for that turn."""
        current = await self.get(session_id) if session_id else None
        _validate_run(machine_id, session_id, current, start)
        after_seq = (current or {}).get("last_seq", 0)
        session = session_id
        operation = None
        close = not session_id and not keep
        config = _request_body(start, options) if start is not None else None
        payload = _request_body(spec, {})
        request_id = payload["request_id"]
        try:
            if config is not None:
                started = await self.start(machine_id, config, timeout=timeout, cancel_event=cancel_event, **options)
                session, operation = started["session_id"], started["operation_id"]
                after_seq = started.get("last_seq", 0)
            if cancel_event is not None and cancel_event.is_set():
                raise WaitCancelled("agent request", request_id)
            sent = await self.send(session, payload)
            if on_event is None:
                turn = await self.wait(session, request_id, timeout=timeout, cancel_event=cancel_event)
            else:
                turn = await self._wait_with_events(session, sent, after_seq, timeout, cancel_event, on_event)
        except (Exception, asyncio.CancelledError) as error:
            try:
                if close and not session and config is not None:
                    receipt = await asyncio.wait_for(self.by_request(machine_id, config["request_id"]), 5)
                    session = receipt["session_id"]
                if session and close:
                    await asyncio.wait_for(self.close(session), 5)
                elif session and isinstance(error, (WaitCancelled, asyncio.CancelledError)):
                    message = await asyncio.wait_for(self.request(session, request_id), 5)
                    if message.get("message_id") and message.get("delivery") != "joined":
                        await asyncio.wait_for(self.interrupt(session, message_id=message["message_id"]), 5)
            except (Exception, asyncio.CancelledError):
                pass
            raise
        result = _result(session, operation, request_id, turn, not close)
        if not result["kept"]:
            try:
                await self.close(session, when_done=True)
            except Exception as error:
                result.update(kept=True, close_error=str(error))
        return result
