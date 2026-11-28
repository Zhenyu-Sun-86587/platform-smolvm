"""Public storage resource and saved-file request shapes."""

import asyncio
import json
import unittest

import httpx

from sandbox_platform import AsyncClient, Client, Mutation
from sandbox_platform.machine_storage import (
    AsyncMachineBackupsResource, AsyncMachineStorageResource, MachineBackupsResource, MachineStorageResource,
)


REMOTE_REF = {
    "closure_digest": "sha256:fixture",
    "bundle_digest": "sha256:bundle",
    "reader_id": "fixture-reader",
    "disk_generations": ["fixture-root", "fixture-volume"],
}


class MachineStorageContract(unittest.TestCase):
    def handle(self, request):
        path = request.url.path
        method = request.method
        if path.endswith("/files/v2/list"):
            self.assertEqual(request.url.params["path"], "/my dir")
            self.assertEqual(request.url.params["snapshot_name"], "alias@snap")
            self.assertEqual(request.url.params["view"], "saved")
            return httpx.Response(200, json={"items": [], "view": {"view_id": "view"}})
        if path.endswith("/files/v2/read"):
            expected = {"path": "/my dir/data", "view_id": "view", "offset": "1", "length": "2"}
            self.assertEqual(dict(request.url.params), expected)
            return httpx.Response(200, content=b"ab")
        if path.endswith("/backups/schedule"):
            self.assertEqual(method, "PUT")
            self.assertEqual(json.loads(request.content), {"retention_seconds": 60, "cron": "* * * * *"})
            self.assertEqual(request.headers["Idempotency-Key"], "intent")
            return httpx.Response(200, json={"enabled": True})
        if path.endswith("/backups/backup/restore"):
            self.assertEqual(method, "POST")
            self.assertEqual(json.loads(request.content), {"confirm": True, "expected_generation": 3})
            self.assertEqual(request.headers["If-Match"], '"2"')
            return httpx.Response(202, json={"operation_id": "restore"})
        if path.endswith("/storage") and method == "GET":
            return httpx.Response(200, json={"backend": "bucket", "bucket_supported": True,
                "status": "active", "durability": "remote_committed", "unsynced": False,
                "remote_ref": REMOTE_REF})
        if path.endswith("/storage"):
            self.assertEqual(method, "PUT")
            self.assertEqual(json.loads(request.content), {"sync": True, "expected_generation": 3})
            return httpx.Response(202, json={"operation_id": "storage"})
        self.fail((method, path))

    def test_saved_and_storage_sync(self):
        intent = Mutation("epoch", "intent")
        with Client("https://platform.test", token="fixture") as client:
            client._http.close()
            client._http = httpx.Client(base_url="https://platform.test/v1/", transport=httpx.MockTransport(self.handle))
            backups = MachineBackupsResource(client)
            storage = MachineStorageResource(client)
            self.assertTrue(backups.schedule_set("m", retention_seconds=60, cron="* * * * *", intent=intent)["enabled"])
            restore = backups.restore("m", "backup", confirm=True, revision=2, generation=3, intent=intent)
            self.assertEqual(restore["operation_id"], "restore")
            self.assertEqual(storage.get("m")["remote_ref"], REMOTE_REF)
            sync = storage.configure("m", sync=True, revision=2, generation=3, intent=intent)
            self.assertEqual(sync["operation_id"], "storage")
            view = client.fs.list("m", "/my dir", view="saved", snapshot_name="alias@snap")["view"]
            self.assertEqual(b"".join(client.fs.read("m", "/my dir/data", view_id=view["view_id"], offset=1, length=2)), b"ab")

    def test_saved_and_storage_async(self):
        intent = Mutation("epoch", "intent")

        async def run():
            async with AsyncClient("https://platform.test", token="fixture") as client:
                await client._http.aclose()
                client._http = httpx.AsyncClient(base_url="https://platform.test/v1/", transport=httpx.MockTransport(self.handle))
                backups = AsyncMachineBackupsResource(client)
                storage = AsyncMachineStorageResource(client)
                schedule = await backups.schedule_set("m", retention_seconds=60, cron="* * * * *", intent=intent)
                self.assertTrue(schedule["enabled"])
                restore = await backups.restore("m", "backup", confirm=True, revision=2, generation=3, intent=intent)
                self.assertEqual(restore["operation_id"], "restore")
                self.assertEqual((await storage.get("m"))["remote_ref"], REMOTE_REF)
                sync = await storage.configure("m", sync=True, revision=2, generation=3, intent=intent)
                self.assertEqual(sync["operation_id"], "storage")
                page = await client.fs.list("m", "/my dir", view="saved", snapshot_name="alias@snap")
                stream = client.fs.read("m", "/my dir/data", view_id=page["view"]["view_id"], offset=1, length=2)
                self.assertEqual(b"".join([chunk async for chunk in stream]), b"ab")

        asyncio.run(run())
