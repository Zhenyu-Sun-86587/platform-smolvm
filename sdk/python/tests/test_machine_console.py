import asyncio
import json
import unittest

import httpx

from sandbox_platform import AsyncClient, Client
from sandbox_platform._wire import http_options


class MachineConsoleContract(unittest.TestCase):
    def wire(self, request):
        if request.url.path == "/v1/machines/suggest-name":
            return httpx.Response(200, json={"name": "quiet-ridge"})
        self.assertEqual(request.url.path, "/v1/machines/m_console/console")
        cursor = request.url.params.get("after")
        if cursor == "0":
            return httpx.Response(200, json={"incarnation": "boot", "next": 5, "data": "Ym9vdAo=", "more": True})
        self.assertEqual(request.url.params.get("incarnation"), "boot")
        self.assertEqual(cursor, "5")
        page = {"incarnation": "boot", "next": 10, "data": "bmV3IQo=", "more": False}
        if request.url.params.get("follow") == "true":
            return httpx.Response(200, text=json.dumps(page) + "\n", headers={"Content-Type": "application/x-ndjson"})
        return httpx.Response(200, json=page)

    def test_sync(self):
        with Client("https://platform.invalid", "management") as client:
            client._http.close()
            client._http = httpx.Client(**http_options("https://platform.invalid", "management", 10, None, True),
                                        transport=httpx.MockTransport(self.wire))
            self.assertEqual(client.machines.suggest_available_name(), "quiet-ridge")
            self.assertEqual(list(client.machines.logs("m_console")), [b"boot\n", b"new!\n"])
            self.assertEqual(list(client.machines.logs("m_console", follow=True, incarnation="boot", after=5)), [b"new!\n"])

    def test_async(self):
        async def exercise():
            async with AsyncClient("https://platform.invalid", "management") as client:
                await client._http.aclose()
                client._http = httpx.AsyncClient(**http_options("https://platform.invalid", "management", 10, None, True),
                                                 transport=httpx.MockTransport(self.wire))
                self.assertEqual(await client.machines.suggest_available_name(), "quiet-ridge")
                self.assertEqual([chunk async for chunk in client.machines.logs("m_console")], [b"boot\n", b"new!\n"])
                tail = client.machines.logs("m_console", follow=True, incarnation="boot", after=5)
                self.assertEqual([chunk async for chunk in tail], [b"new!\n"])

        asyncio.run(exercise())
