"""Typed, streaming v2 filesystem resources shared by both client transports."""

from __future__ import annotations

from base64 import b64encode
from typing import AsyncIterable, AsyncIterator, Iterable, Iterator, Literal, TypedDict
from urllib.parse import quote, urlencode

from ._wire import item, mutation_headers

FilePath = str | bytes
FileOverwrite = Literal["reject", "replace"]
FileOperation = Literal["mkdir", "remove", "copy", "rename"]


class FileCapabilities(TypedDict, total=False):
    version: Literal[1, 2]
    desktop_owner: Literal[True]
    operations: list[str]
    max_upload_bytes: int
    max_download_bytes: int
    max_archive_entries: int
    home: str
    home_bytes: str


class SavedFileMount(TypedDict, total=False):
    path: str
    path_bytes: str
    volume_id: str
    generation_id: str
    filesystem: str
    reason: str


class FileView(TypedDict, total=False):
    source_kind: Literal["live_guest", "saved_filesystem"]
    capture_id: str
    view_id: str
    captured_at: str
    read_only: bool
    scope: str | list[str]
    mounts: list[SavedFileMount]
    execution_epoch: int


class FileEntry(TypedDict, total=False):
    name: str
    path: str
    path_bytes: str
    type: Literal["file", "directory", "symlink", "fifo", "socket", "character_device", "block_device", "other"]
    size: int
    mode: int
    modified_at: str


class FilePage(TypedDict, total=False):
    items: list[FileEntry]
    next_cursor: str
    view: FileView


class FileTransferItem(TypedDict, total=False):
    path: str
    path_bytes: str
    state: str
    code: str
    file_code: str


class FileTransfer(TypedDict, total=False):
    id: str
    state: Literal["running", "completed", "cancelled", "failed", "outcome_unknown"]
    bytes: int
    size: int
    sha256: str
    items: list[FileTransferItem]
    code: str
    file_code: str
    message: str
    cancel_requested: bool


class FileLocation(TypedDict):
    path: str
    path_bytes: str


def _base(machine_id: str) -> str:
    return item("machines", machine_id) + "/files/v2"


def _path_fields(path: FilePath, field="path") -> dict[str, str]:
    if isinstance(path, bytes):
        return {field + "_bytes": b64encode(path).decode("ascii")}
    return {field: path}


def _read_target(machine_id, route, path, *, view=None, view_id=None, **options):
    values = {
        **_path_fields(path), "view": view, "view_id": view_id,
        **{key: str(value).lower() if isinstance(value, bool) else value for key, value in options.items()},
    }
    query = urlencode({key: value for key, value in values.items() if value is not None})
    return _base(machine_id) + "/" + route + "?" + query


def _transfer(machine_id, transfer_id):
    return item(_base(machine_id) + "/transfers", transfer_id)


def _operation(operation, path, *, destination=None, recursive=False, overwrite="reject"):
    return {
        "operation": operation, **_path_fields(path), "recursive": recursive,
        **({} if destination is None else {**_path_fields(destination, "destination"), "overwrite": overwrite}),
    }


def _write_request(machine_id, route, path, intent, revision, *, size, sha256, overwrite, follow):
    if not isinstance(size, int) or isinstance(size, bool) or size < 0:
        raise ValueError("A nonnegative size is required for streaming file uploads")
    if len(sha256) != 64 or any(char not in "0123456789abcdefABCDEF" for char in sha256):
        raise ValueError("A SHA-256 hex digest is required")
    params = {**_path_fields(path), "overwrite": overwrite}
    if route == "write":
        params["follow"] = str(follow).lower()
    headers = mutation_headers(intent, revision)
    headers["Content-Type"] = "application/x-tar" if route == "archive" else "application/octet-stream"
    headers["X-File-Size"] = str(size)
    headers["X-Content-SHA256"] = sha256.lower()
    return _base(machine_id) + "/" + route + "?" + urlencode(params), headers


class FileSystemResource:
    def __init__(self, client):
        self._client = client

    def capabilities(self, machine_id: str) -> FileCapabilities:
        return self._client.get(_base(machine_id) + "/capabilities")

    def list(self, machine_id: str, path: FilePath, *, cursor="", limit=100, view=None, view_id=None,
             snapshot_id=None, snapshot_name=None) -> FilePage:
        return self._client.get(_read_target(machine_id, "list", path, cursor=cursor, limit=limit, view=view, view_id=view_id, snapshot_id=snapshot_id, snapshot_name=snapshot_name))

    def stat(self, machine_id: str, path: FilePath, *, follow=True, view=None, view_id=None) -> FileEntry:
        return self._client.get(_read_target(machine_id, "stat", path, follow=follow, view=view, view_id=view_id))

    def exists(self, machine_id: str, path: FilePath, *, follow=True, view=None, view_id=None) -> bool:
        return self._client.get(_read_target(machine_id, "exists", path, follow=follow, view=view, view_id=view_id))["exists"]

    def realpath(self, machine_id: str, path: FilePath, *, view=None, view_id=None) -> FileLocation:
        return self._client.get(_read_target(machine_id, "realpath", path, view=view, view_id=view_id))

    def read(self, machine_id: str, path: FilePath, *, offset=None, length=None, view=None, view_id=None) -> Iterator[bytes]:
        return self._client.download(_read_target(machine_id, "read", path, offset=offset, length=length, view=view, view_id=view_id))

    download = read

    def archive(self, machine_id: str, path: FilePath, *, view=None, view_id=None) -> Iterator[bytes]:
        return self._client.download(_read_target(machine_id, "archive", path, view=view, view_id=view_id))

    def write(self, machine_id: str, path: FilePath, content: bytes | Iterable[bytes], *, size: int,
              sha256: str, overwrite: FileOverwrite = "reject", follow=False, intent=None, revision=None) -> FileTransfer:
        return self._send(machine_id, "write", path, content, size=size, sha256=sha256, overwrite=overwrite,
                          follow=follow, intent=intent, revision=revision)

    upload = write

    def upload_archive(self, machine_id: str, parent: FilePath, content: bytes | Iterable[bytes], *, size: int,
                       sha256: str, overwrite: FileOverwrite = "reject", intent=None, revision=None) -> FileTransfer:
        return self._send(machine_id, "archive", parent, content, size=size, sha256=sha256, overwrite=overwrite,
                          follow=False, intent=intent, revision=revision)

    def _send(self, machine_id, route, path, content, *, intent, revision, **options):
        intent = intent or self._client.intent()
        target, headers = _write_request(machine_id, route, path, intent, revision, **options)
        return self._client._mutation_request("PUT", target, intent, content=content, headers=headers)

    def mkdir(self, machine_id: str, path: FilePath, **options) -> FileTransfer:
        return self._operate(machine_id, "mkdir", path, **options)

    def remove(self, machine_id: str, path: FilePath, **options) -> FileTransfer:
        return self._operate(machine_id, "remove", path, **options)

    def copy(self, machine_id: str, path: FilePath, destination: FilePath, **options) -> FileTransfer:
        return self._operate(machine_id, "copy", path, destination=destination, **options)

    def rename(self, machine_id: str, path: FilePath, destination: FilePath, **options) -> FileTransfer:
        return self._operate(machine_id, "rename", path, destination=destination, **options)

    def _operate(self, machine_id, operation, path, *, intent=None, revision=None, **options):
        return self._client.mutate(_base(machine_id) + "/operations", _operation(operation, path, **options),
                                   intent=intent, revision=revision)

    def transfer(self, machine_id: str, transfer_id: str) -> FileTransfer:
        return self._client.get(_transfer(machine_id, transfer_id))

    def cancel(self, machine_id: str, transfer_id: str) -> FileTransfer:
        intent = self._client.intent()
        return self._client._request("DELETE", _transfer(machine_id, transfer_id),
                                     headers={"If-Control-Epoch": intent.epoch}).json()

    def list_handoffs(self, machine_id: str, *, limit: int = 20) -> dict:
        return self._client.get(f"machines/{quote(machine_id, safe='')}/handoffs?limit={limit}")

    def plan_handoff(self, machine_id: str, *, remote_path: str = "", local_name: str = "",
                     include_git: bool = True, all: bool = False, excludes: list[str] | None = None) -> dict:
        body = {
            "remote_path": remote_path,
            "local_name": local_name,
            "include_git": include_git,
            "all": all,
            "excludes": list(excludes or []),
        }
        return self._client._request("POST", f"machines/{quote(machine_id, safe='')}/handoff/plan", json=body).json()


class AsyncFileSystemResource:
    def __init__(self, client):
        self._client = client

    async def capabilities(self, machine_id: str) -> FileCapabilities:
        return await self._client.get(_base(machine_id) + "/capabilities")

    async def list(self, machine_id: str, path: FilePath, *, cursor="", limit=100, view=None, view_id=None,
             snapshot_id=None, snapshot_name=None) -> FilePage:
        return await self._client.get(_read_target(machine_id, "list", path, cursor=cursor, limit=limit, view=view, view_id=view_id, snapshot_id=snapshot_id, snapshot_name=snapshot_name))

    async def stat(self, machine_id: str, path: FilePath, *, follow=True, view=None, view_id=None) -> FileEntry:
        return await self._client.get(_read_target(machine_id, "stat", path, follow=follow, view=view, view_id=view_id))

    async def exists(self, machine_id: str, path: FilePath, *, follow=True, view=None, view_id=None) -> bool:
        return (await self._client.get(_read_target(machine_id, "exists", path, follow=follow, view=view, view_id=view_id)))["exists"]

    async def realpath(self, machine_id: str, path: FilePath, *, view=None, view_id=None) -> FileLocation:
        return await self._client.get(_read_target(machine_id, "realpath", path, view=view, view_id=view_id))

    def read(self, machine_id: str, path: FilePath, *, offset=None, length=None, view=None, view_id=None) -> AsyncIterator[bytes]:
        return self._client.download(_read_target(machine_id, "read", path, offset=offset, length=length, view=view, view_id=view_id))

    download = read

    def archive(self, machine_id: str, path: FilePath, *, view=None, view_id=None) -> AsyncIterator[bytes]:
        return self._client.download(_read_target(machine_id, "archive", path, view=view, view_id=view_id))

    async def write(self, machine_id: str, path: FilePath, content: bytes | AsyncIterable[bytes], *, size: int,
                    sha256: str, overwrite: FileOverwrite = "reject", follow=False, intent=None, revision=None) -> FileTransfer:
        return await self._send(machine_id, "write", path, content, size=size, sha256=sha256, overwrite=overwrite,
                                follow=follow, intent=intent, revision=revision)

    upload = write

    async def upload_archive(self, machine_id: str, parent: FilePath, content: bytes | AsyncIterable[bytes], *, size: int,
                             sha256: str, overwrite: FileOverwrite = "reject", intent=None, revision=None) -> FileTransfer:
        return await self._send(machine_id, "archive", parent, content, size=size, sha256=sha256, overwrite=overwrite,
                                follow=False, intent=intent, revision=revision)

    async def _send(self, machine_id, route, path, content, *, intent, revision, **options):
        intent = intent or await self._client.intent()
        target, headers = _write_request(machine_id, route, path, intent, revision, **options)
        return await self._client._mutation_request("PUT", target, intent, content=content, headers=headers)

    async def mkdir(self, machine_id: str, path: FilePath, **options) -> FileTransfer:
        return await self._operate(machine_id, "mkdir", path, **options)

    async def remove(self, machine_id: str, path: FilePath, **options) -> FileTransfer:
        return await self._operate(machine_id, "remove", path, **options)

    async def copy(self, machine_id: str, path: FilePath, destination: FilePath, **options) -> FileTransfer:
        return await self._operate(machine_id, "copy", path, destination=destination, **options)

    async def rename(self, machine_id: str, path: FilePath, destination: FilePath, **options) -> FileTransfer:
        return await self._operate(machine_id, "rename", path, destination=destination, **options)

    async def _operate(self, machine_id, operation, path, *, intent=None, revision=None, **options):
        return await self._client.mutate(_base(machine_id) + "/operations", _operation(operation, path, **options),
                                         intent=intent, revision=revision)

    async def transfer(self, machine_id: str, transfer_id: str) -> FileTransfer:
        return await self._client.get(_transfer(machine_id, transfer_id))

    async def cancel(self, machine_id: str, transfer_id: str) -> FileTransfer:
        intent = await self._client.intent()
        response = await self._client._request("DELETE", _transfer(machine_id, transfer_id),
                                               headers={"If-Control-Epoch": intent.epoch})
        return response.json()

    async def list_handoffs(self, machine_id: str, *, limit: int = 20) -> dict:
        return await self._client.get(f"machines/{quote(machine_id, safe='')}/handoffs?limit={limit}")

    async def plan_handoff(self, machine_id: str, *, remote_path: str = "", local_name: str = "",
                           include_git: bool = True, all: bool = False, excludes: list[str] | None = None) -> dict:
        body = {
            "remote_path": remote_path,
            "local_name": local_name,
            "include_git": include_git,
            "all": all,
            "excludes": list(excludes or []),
        }
        response = await self._client._request("POST", f"machines/{quote(machine_id, safe='')}/handoff/plan", json=body)
        return response.json()
