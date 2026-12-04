import asyncio
import inspect
import json
import unittest

import httpx

from sandbox_platform import AsyncClient, Client, Mutation, PlatformError


class MachineLabelContract(unittest.TestCase):
    def test_public_labels(self):
        async def exercise(client):
            async def call(method, *args, **kwargs):
                result = method(*args, **kwargs)
                return await result if inspect.isawaitable(result) else result

            selectors = ("env=preview", "gpu")
            machines = client.machines
            rows = machines.list(labels=selectors, limit=1)
            if isinstance(client, AsyncClient):
                rows = [row async for row in rows]
            self.assertEqual([row["machine_id"] for row in rows], ["first", "second"])
            first = await call(machines.list_page, labels=selectors, limit=1)
            second = await call(machines.list_page, labels=selectors, limit=1, cursor=first["next_cursor"])
            self.assertEqual(second["items"][0]["machine_id"], "second")
            intent = Mutation("epoch", "set-label")
            labels = await call(machines.get_labels, "first")
            updated = await call(machines.add_labels, "first", {"env": "preview"},
                                 expected_revision=labels["revision"], intent=intent)
            with self.assertRaises(PlatformError) as conflict:
                await call(machines.remove_labels, "first", ["obsolete"], expected_revision=labels["revision"],
                           intent=Mutation("epoch", "stale-label"))
            self.assertEqual((conflict.exception.status, conflict.exception.code), (409, "REVISION_CONFLICT"))
            await call(machines.remove_labels, "first", ["obsolete"], expected_hash=updated["hash"],
                       intent=Mutation("epoch", "remove-label"))
            vm = await call(machines.get, "first")
            self.assertEqual(vm["labels"], {"keep": "yes", "env": "preview"})

        def transport():
            labels = {"keep": "yes", "obsolete": "yes"}
            revision = 1

            def handle(req):
                nonlocal revision
                if req.url.path == "/v1/machines":
                    self.assertEqual(req.url.params.get_list("label"), ["env=preview", "gpu"])
                    self.assertEqual(req.url.params["limit"], "1")
                    cursor = req.url.params["cursor"]
                    self.assertIn(cursor, ("", "first"))
                    return httpx.Response(200, json={"items": [{"machine_id": "second" if cursor else "first"}],
                                                     "next_cursor": "" if cursor else "first"})
                if req.url.path == "/v1/machines/first":
                    return httpx.Response(200, json={"machine_id": "first", "labels": labels})
                self.assertEqual(req.url.path, "/v1/machines/first/labels")
                if req.method == "PATCH":
                    self.assertEqual(req.headers["If-Control-Epoch"], "epoch")
                    body = json.loads(req.content)
                    key = req.headers["Idempotency-Key"]
                    if key == "stale-label":
                        self.assertEqual(body, {"remove": ["obsolete"], "expected_revision": 1})
                        return httpx.Response(409, json={"error": {"code": "REVISION_CONFLICT"}})
                    if key == "set-label":
                        self.assertEqual(body, {"set": {"env": "preview"}, "expected_revision": 1})
                        labels.update(body["set"])
                    else:
                        self.assertEqual(key, "remove-label")
                        self.assertEqual(body, {"remove": ["obsolete"], "expected_hash": "hash-2"})
                        del labels["obsolete"]
                    revision += 1
                return httpx.Response(200, json={"labels": labels, "revision": revision, "hash": f"hash-{revision}"})

            return httpx.MockTransport(handle)

        for kind in (Client, AsyncClient):
            with self.subTest(client=kind.__name__):
                origin = "https://platform.invalid"
                client = kind(origin, "token")
                if kind is Client:
                    with client:
                        client._http.close()
                        client._http = httpx.Client(base_url=origin + "/v1/", transport=transport())
                        asyncio.run(exercise(client))
                else:
                    async def run():
                        async with client:
                            await client._http.aclose()
                            client._http = httpx.AsyncClient(base_url=origin + "/v1/", transport=transport())
                            await exercise(client)
                    asyncio.run(run())
