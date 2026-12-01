"""Shared request and cursor helpers for both HTTP transports."""

from __future__ import annotations

import asyncio
import base64
from dataclasses import dataclass
import json
from typing import Any
from urllib.parse import quote, unquote, urlencode, urlsplit

import httpx

from .errors import WaitCancelled


TERMINAL_OPERATIONS = frozenset(("succeeded", "failed", "cancelled", "recovery_required"))
TERMINAL_TASKS = frozenset(("succeeded", "failed", "cancelled", "interrupted"))


@dataclass(frozen=True)
class Mutation:
    epoch: str
    key: str


@dataclass(frozen=True)
class Event:
    id: str
    type: str
    data: Any


def revision_wait(until, on_update, field="revision"):
    def params(previous):
        if on_update is None:
            return {"until": until}
        return {"until": "change", "after_revision": previous[field] if previous else 0}
    return params


def state_wait(previous):
    return {"after_state": previous["state"]} if previous else {}


async def cancellable(read, event, resource, ident):
    if event is None:
        return await read

    async def wait_thread_event():
        # A threading.Event has no cancellable subscription. Sample the local flag
        # without creating a thread that could outlive a completed HTTP request.
        while not event.is_set():
            await asyncio.sleep(0.05)

    pending = asyncio.ensure_future(read)
    stop = asyncio.create_task(event.wait() if isinstance(event, asyncio.Event) else wait_thread_event())
    try:
        if not event.is_set():
            done, _ = await asyncio.wait((pending, stop), return_when=asyncio.FIRST_COMPLETED)
            if stop not in done and not event.is_set():
                return pending.result()
        raise WaitCancelled(resource, ident)
    finally:
        stop.cancel()
        pending.cancel()
        await asyncio.gather(stop, pending, return_exceptions=True)


def item(collection, ident):
    return f"{collection}/{quote(ident, safe='')}"


def origin(url):
    parsed = urlsplit(url)
    if (
        parsed.scheme not in {"http", "https"} or not parsed.netloc
        or parsed.path not in {"", "/"} or parsed.query or parsed.fragment
        or parsed.username is not None
    ):
        raise ValueError("expected an HTTP or HTTPS platform origin")
    return parsed


def relative(path):
    pathname = path.split("?", 1)[0]
    if (
        not pathname or pathname.startswith("/") or ":" in pathname or "\\" in pathname
        or "#" in path or any(unquote(part) in (".", "..") for part in pathname.split("/"))
    ):
        raise ValueError("expected a relative API path")
    return path


def http_options(url, token, timeout, connect_timeout, verify, *, cookies=None, csrf_token=None):
    if connect_timeout is not None:
        timeout = httpx.Timeout(timeout, connect=connect_timeout)
    headers = {"Authorization": f"Bearer {token}"} if token else {}
    if csrf_token is not None:
        headers.update({"Origin": url.rstrip("/"), "X-CSRF-Token": csrf_token})
    return {
        "base_url": url.rstrip("/") + "/v1/",
        "cookies": cookies,
        "headers": headers,
        "follow_redirects": False,
        "timeout": timeout,
        "verify": verify,
    }


def mutation_headers(intent, revision):
    headers = {"If-Control-Epoch": intent.epoch, "Idempotency-Key": intent.key}
    if revision is not None:
        headers["If-Match"] = f'"{revision}"'
    return headers


def file_route(machine_id, path):
    return item("machines", machine_id) + "/files?" + urlencode({"path": path})


def validate_file_slice(offset, limit):
    if offset < 0 or limit is not None and limit < 0:
        raise ValueError("file offset and limit must be nonnegative")


def next_page(page, seen):
    cursor = page.get("next_cursor")
    if cursor and cursor in seen:
        raise ValueError("server did not advance cursor")
    if cursor:
        seen.add(cursor)
    return cursor


def task_page(chunk, offset, wait):
    data = base64.b64decode(chunk["data_base64"] or "", validate=True)
    start, nxt, gap = chunk["start"], chunk["next"], chunk.get("gap", False)
    if nxt < offset or data and nxt == offset:
        raise ValueError("invalid task output cursor")
    value = (start, data, nxt, gap) if data or gap or nxt != offset else None
    return value, nxt, chunk["complete"] or (not wait and not data)


def exec_page(page, cursor, wait):
    nxt = page["next"]
    if nxt < cursor or page.get("output") and nxt == cursor:
        raise ValueError("invalid exec output cursor")
    value = page if nxt != cursor or page.get("gap") or page["done"] else None
    return value, nxt, (page["done"] and nxt >= page["end"]) or (not wait and nxt == cursor)


def event_headers(cursor):
    headers = {"Accept": "text/event-stream"}
    if cursor:
        headers["Last-Event-ID"] = cursor
    return headers


class EventParser:
    def __init__(self, cursor):
        self.id = cursor
        self.type = "message"
        self.data = []

    def feed(self, line):
        if not line:
            event = Event(self.id, self.type, json.loads("\n".join(self.data))) if self.data else None
            self.type, self.data = "message", []
            return event
        field, _, value = line.partition(":")
        if value.startswith(" "):
            value = value[1:]
        if field == "id" and "\0" not in value:
            self.id = value
        elif field == "event":
            self.type = value
        elif field == "data":
            self.data.append(value)


def already_observed(cursor, candidate):
    if not cursor or not candidate:
        return False
    if cursor == candidate:
        return True
    epoch, _, sequence = cursor.rpartition(":")
    candidate_epoch, _, candidate_sequence = candidate.rpartition(":")
    return (
        bool(epoch) and epoch == candidate_epoch and sequence.isdecimal() and candidate_sequence.isdecimal()
        and int(candidate_sequence) <= int(sequence)
    )
