import json
import unittest

import httpx

from sandbox_platform import AsyncClient, Client, MachineSpecBuilder, Mutation


ORIGIN = "https://platform.invalid"
INTENT = Mutation("epoch", "restore-spec")


class SnapshotRestoreSpecTests(unittest.IsolatedAsyncioTestCase):
    def transport(self, calls):
        def handle(request):
            calls.append((request.url.path, json.loads(request.content)))
            return httpx.Response(202, json={"operation_id": "op"})
        return httpx.MockTransport(handle)

    def test_public_sync_create_fork_and_restore(self):
        calls = []
        builder = MachineSpecBuilder().with_env({"TASK": "restore"}).isolated()
        with Client(ORIGIN, "token") as client:
            client._http.close()
            client._http = httpx.Client(base_url=ORIGIN + "/v1/", transport=self.transport(calls))
            client.machines.spec.create("independent", builder, isolated=True, intent=INTENT)
            client.fork("vm", "child", isolated=False, intent=INTENT, revision=3, generation=2)
            client.restore("snap_fixed", "restored", spec=builder, intent=INTENT)
        self.assertEqual(calls, [
            ("/v1/machines", {"name": "independent", "isolated": True, "spec": builder.build()}),
            ("/v1/machines/vm/forks", {"child_name": "child", "isolated": False, "expected_generation": 2}),
            ("/v1/restores", {"snapshot_id": "snap_fixed", "name": "restored", "spec": builder.build()}),
        ])

    async def test_public_async_named_restore_preserves_empty_networks(self):
        calls = []
        async with AsyncClient(ORIGIN, "token") as client:
            await client._http.aclose()
            client._http = httpx.AsyncClient(base_url=ORIGIN + "/v1/", transport=self.transport(calls))
            await client.snapshot_versions.restore("daily@snap_fixed", "restored", isolated=False,
                                                    spec={"version": 1, "networks": []}, intent=INTENT)
        self.assertEqual(calls, [
            ("/v1/restores", {"from_snapshot": "daily@snap_fixed", "name": "restored", "isolated": False,
                              "spec": {"version": 1, "networks": []}}),
        ])
