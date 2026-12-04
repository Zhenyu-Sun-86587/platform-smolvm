import asyncio
import unittest

import httpx

from sandbox_platform import AsyncClient, Client, Mutation


ORIGIN = "https://platform.invalid"
INTENT = Mutation("epoch", "first-exec")


def transport(test, requests):
    def handle(request):
        requests.append(request.url.path)
        if request.url.path.endswith("/wait"):
            if len(requests) == 4:
                test.assertEqual(dict(request.url.params), {"until": "capability", "capability": "lifecycle.stop"})
            else:
                condition = "ssh" if len(requests) == 3 else "exec"
                test.assertEqual(list(request.url.params.multi_items()), [("until", condition)])
            return httpx.Response(200, json={"machine_id": "vm", "ready": False, "binding": {"execution_epoch": 9}})
        test.assertEqual(request.url.path, "/v1/machines/vm/execs")
        test.assertEqual(request.headers["If-Match"], '"4"')
        return httpx.Response(201, json={"exec_id": "first"})
    return httpx.MockTransport(handle)


class MachineExecReadiness(unittest.IsolatedAsyncioTestCase):
    async def test_sync_public_wait_then_exec(self):
        requests = []
        with Client(ORIGIN, "token") as client:
            client._http.close()
            client._http = httpx.Client(base_url=ORIGIN + "/v1/", transport=transport(self, requests))
            machine = client.machines.wait_exec_ready("vm")
            self.assertFalse(machine["ready"])
            self.assertEqual(client.execs.start("vm", {"argv": ["/bin/true"]}, intent=INTENT, revision=4)["exec_id"], "first")
            self.assertEqual(client.machines.wait_ssh_ready("vm")["binding"]["execution_epoch"], 9)
            self.assertEqual(client.machines.wait_capability("vm", "lifecycle.stop")["binding"]["execution_epoch"], 9)
        self.assertEqual(len(requests), 4)

    async def test_async_public_wait_then_exec(self):
        requests = []
        async with AsyncClient(ORIGIN, "token") as client:
            await client._http.aclose()
            client._http = httpx.AsyncClient(base_url=ORIGIN + "/v1/", transport=transport(self, requests))
            machine = await client.machines.wait_exec_ready("vm", cancel_event=asyncio.Event())
            self.assertFalse(machine["ready"])
            started = await client.execs.start("vm", {"argv": ["/bin/true"]}, intent=INTENT, revision=4)
            self.assertEqual(started["exec_id"], "first")
            self.assertEqual((await client.machines.wait_ssh_ready("vm"))["binding"]["execution_epoch"], 9)
            result = await client.machines.wait_capability("vm", "lifecycle.stop")
            self.assertEqual(result["binding"]["execution_epoch"], 9)
        self.assertEqual(len(requests), 4)
