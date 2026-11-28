"""Shared request and cursor helpers for both HTTP transports."""

from __future__ import annotations

import base64
from dataclasses import dataclass
import json
from typing import Any
from urllib.parse import quote, unquote, urlencode, urlsplit

import httpx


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


def task_chunk(chunk, offset):
    data = base64.b64decode(chunk["data_base64"] or "", validate=True)
    start, nxt, gap = chunk["start"], chunk["next"], chunk.get("gap", False)
    if nxt < offset or data and nxt == offset:
        raise ValueError("invalid task output cursor")
    return start, data, nxt, gap


def exec_cursor(page, cursor):
    nxt = page["next"]
    if nxt < cursor or page.get("output") and nxt == cursor:
        raise ValueError("invalid exec output cursor")
    return nxt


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
