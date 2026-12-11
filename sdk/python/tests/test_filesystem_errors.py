import errno
import inspect
import unittest

import httpx

from sandbox_platform import AsyncClient, Client, FilesystemError, Mutation, PlatformError


def reply(request):
    path = request.url.params.get("path")
    if path == "/missing" and request.url.path.endswith("/exists"):
        return httpx.Response(200, json={"exists": False})
    if path == "/missing":
        status, code, file_code = 404, "NOT_FOUND", "FILE_NOT_FOUND"
    elif path == "/protected":
        status, code, file_code = 403, "PERMISSION_DENIED", "FILE_PERMISSION_DENIED"
    elif request.url.path.endswith("/operations"):
        status, code, file_code = 409, "FILE_NOT_DIRECTORY", "FILE_NOT_DIRECTORY"
    else:
        status, code, file_code = 403, "PERMISSION_DENIED", None
    detail = {"code": code, "message": "test failure", "request_id": "req_test"}
    if file_code:
        detail["file_code"] = file_code
    return httpx.Response(status, json={"error": detail})


class FilesystemErrors(unittest.IsolatedAsyncioTestCase):
    async def exercise(self, client):
        async def call(method, *args, **kwargs):
            result = method(*args, **kwargs)
            return await result if inspect.isawaitable(result) else result

        async def read(path):
            result = client.fs.read("machine", path)
            return [chunk async for chunk in result] if hasattr(result, "__aiter__") else list(result)

        self.assertFalse(await call(client.fs.exists, "machine", "/missing"))
        with self.assertRaises(FileNotFoundError) as missing:
            await read("/missing")
        self.assertIsInstance(missing.exception, PlatformError)
        self.assertEqual((missing.exception.errno, missing.exception.filename, missing.exception.request_id),
                         (errno.ENOENT, "/missing", "req_test"))
        with self.assertRaises(PermissionError) as denied:
            await call(client.fs.exists, "machine", "/protected")
        self.assertEqual(denied.exception.errno, errno.EACCES)
        with self.assertRaises(NotADirectoryError) as wrong_type:
            await call(client.fs.mkdir, "machine", b"/file/child", intent=Mutation("epoch", "key"))
        self.assertEqual((wrong_type.exception.errno, wrong_type.exception.filename), (errno.ENOTDIR, b"/file/child"))
        with self.assertRaises(PlatformError) as auth:
            await call(client.fs.stat, "unauthorized", "/other")
        self.assertNotIsInstance(auth.exception, FilesystemError)
        self.assertEqual(auth.exception.code, "PERMISSION_DENIED")

    async def test_sync(self):
        with Client("https://platform.invalid") as client:
            client._http.close()
            client._http = httpx.Client(base_url="https://platform.invalid/v1/", transport=httpx.MockTransport(reply))
            await self.exercise(client)

    async def test_async(self):
        async with AsyncClient("https://platform.invalid") as client:
            await client._http.aclose()
            client._http = httpx.AsyncClient(base_url="https://platform.invalid/v1/", transport=httpx.MockTransport(reply))
            await self.exercise(client)

    async def test_handoff_list_and_plan(self):
        def handle(request):
            if request.method == "GET" and request.url.path == "/v1/machines/m_box/handoffs":
                return httpx.Response(200, json={"machine_id": "m_box", "items": [{"handoff_id": "hoff_1"}]})
            if request.method == "POST" and request.url.path == "/v1/machines/m_box/handoff/plan":
                return httpx.Response(200, json={"machine_id": "m_box", "remote_path": "/home/pock/workspace/app"})
            raise AssertionError(f"Unexpected {request.method} {request.url}")

        for client_type in (Client, AsyncClient):
            client = client_type("https://platform.invalid")
            options = {"base_url": "https://platform.invalid/v1/", "transport": httpx.MockTransport(handle)}
            if client_type is Client:
                client._http.close()
                client._http = httpx.Client(**options)
                with client:
                    self.assertEqual(client.fs.list_handoffs("m_box")["items"][0]["handoff_id"], "hoff_1")
                    self.assertEqual(client.fs.plan_handoff("m_box", local_name="app")["remote_path"], "/home/pock/workspace/app")
            else:
                await client._http.aclose()
                client._http = httpx.AsyncClient(**options)
                async with client:
                    self.assertEqual((await client.fs.list_handoffs("m_box"))["items"][0]["handoff_id"], "hoff_1")
                    self.assertEqual((await client.fs.plan_handoff("m_box", local_name="app"))["remote_path"], "/home/pock/workspace/app")
