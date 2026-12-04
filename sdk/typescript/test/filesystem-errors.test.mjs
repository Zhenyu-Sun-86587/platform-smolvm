import assert from "node:assert/strict"
import { test } from "node:test"
import { BrowserClient, FilesystemError, MachineFileNotFoundError, PlatformError } from "@sandbox-platform/client/browser"
import { NodeClient } from "@sandbox-platform/client/node"

for (const Client of [BrowserClient, NodeClient]) {
  test(`${Client.name} distinguishes filesystem errors and machine permissions`, async t => {
    const client = new Client("https://platform.invalid", "fixture-token", { fetch: async url => {
      const path = url.searchParams.get("path")
      if (path === "/missing" && url.pathname.endsWith("/exists")) return Response.json({ exists: false })
      const [status, code, file_code] = path === "/missing" ? [404, "NOT_FOUND", "FILE_NOT_FOUND"]
        : path === "/protected" ? [403, "PERMISSION_DENIED", "FILE_PERMISSION_DENIED"]
        : url.pathname.endsWith("/operations") ? [409, "FILE_NOT_DIRECTORY", "FILE_NOT_DIRECTORY"]
        : [403, "PERMISSION_DENIED"]
      return Response.json({ error: { code, file_code, message: "test failure", request_id: "req_test" } }, { status })
    } })
    t.after(() => client.close())

    assert.equal(await client.fs.exists("machine", "/missing"), false)
    await assert.rejects(client.fs.read("machine", "/missing"), error => error instanceof MachineFileNotFoundError
      && error instanceof PlatformError && error.code === "ENOENT" && error.path === "/missing"
      && error.platformCode === "NOT_FOUND" && error.requestId === "req_test")
    await assert.rejects(client.fs.exists("machine", "/protected"), { code: "EACCES" })
    const rawPath = new Uint8Array([47, 102, 255])
    await assert.rejects(client.fs.mkdir("machine", rawPath, { intent: { epoch: "epoch", key: "key" } }),
      { code: "ENOTDIR", path: rawPath })
    await assert.rejects(client.fs.stat("unauthorized", "/other"), error => error instanceof PlatformError
      && !(error instanceof FilesystemError) && error.code === "PERMISSION_DENIED")
  })
}
