import unittest

import httpx

from sandbox_platform import AsyncClient, Client


ORIGIN = "https://platform.invalid"
LOCAL = {"runtime_instance_id": "system-local", "worker_id": "local-worker",
         "capabilities": {"boot.system": {"supported": True}}}
REMOTE = {"runtime_instance_id": "system-remote", "worker_id": "enrolled-worker",
          "capabilities": {"boot.system": {"status": "supported"}}}


def fixture(test, profiles):
    def handle(request):
        test.assertEqual(request.url.path, "/v1/runtime-profiles")
        if not request.url.params.get("cursor"):
            return httpx.Response(200, json={
                "items": [{"runtime_instance_id": "oci-only", "capabilities": {"boot.oci": {"supported": True}}}],
                "next_cursor": "oci-only",
            })
        test.assertEqual(request.url.params["cursor"], "oci-only")
        return httpx.Response(200, json={"items": profiles})
    return httpx.MockTransport(handle)


class MachineSystemPlacementTest(unittest.IsolatedAsyncioTestCase):
    def test_sync_local_and_missing(self):
        for profiles in ([LOCAL], []):
            with self.subTest(profiles=profiles), Client(ORIGIN, "token") as client:
                client._http.close()
                client._http = httpx.Client(base_url=ORIGIN + "/v1/", transport=fixture(self, profiles))
                if profiles:
                    self.assertEqual(client.machines.system_placement(),
                                     {"boot_mode": "system", "runtime_instance_id": "system-local"})
                else:
                    with self.assertRaisesRegex(ValueError, r"supports boot\.system"):
                        client.machines.system_placement()

    async def test_async_remote_placement(self):
        async with AsyncClient(ORIGIN, "token") as client:
            await client._http.aclose()
            client._http = httpx.AsyncClient(base_url=ORIGIN + "/v1/", transport=fixture(self, [LOCAL, REMOTE]))
            self.assertEqual(await client.machines.system_placement(), {"boot_mode": "system", "placement": {"mode": "auto"}})
