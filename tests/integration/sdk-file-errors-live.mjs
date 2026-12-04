import assert from "node:assert/strict"
import { Client, PlatformError } from "../../sdk/typescript/dist/index.js"

const [machine, root] = process.argv.slice(2)
const client = new Client(process.env.SDK_TEST_ORIGIN, process.env.SDK_TEST_TOKEN)
const reader = new Client(process.env.SDK_TEST_ORIGIN, process.env.SDK_TEST_READ_TOKEN)
const marker = root + "/marker"
try {
  await assert.rejects(client.fs.stat(machine, root + "/missing"), { code: "ENOENT" })
  assert.equal(await client.fs.exists(machine, root + "/missing"), false)
  await assert.rejects(client.fs.list(machine, marker), { code: "ENOTDIR" })
  const { revision } = await client.machines.get(machine)
  await assert.rejects(client.fs.remove(machine, marker, { revision }),
    error => error.code === "EACCES" || error.code === "EPERM")
  await assert.rejects(reader.fs.remove(machine, marker, { revision }),
    error => error instanceof PlatformError && error.status === 403 && error.code === "PERMISSION_DENIED")
} finally {
  await reader.close()
  await client.close()
}
