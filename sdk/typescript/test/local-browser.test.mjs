import assert from "node:assert/strict"
import { mkdtemp, rm, writeFile } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import { GuestClient } from "../dist/node.js"

test("Guest SDK passes the selected device to the CLI and uses its loopback CDP URL", async () => {
  const directory = await mkdtemp(join(tmpdir(), "guest-browser-sdk-"))
  const sandboxctl = join(directory, "sandboxctl")
  try {
    await writeFile(sandboxctl, `#!/bin/sh
if [ "$*" != "guest --relay-port 6010 local browser -- selected mac" ]; then
  echo "unexpected arguments" >&2
  exit 1
fi
printf '%s\\n' '{"cdp_url":"ws://127.0.0.1:32189/0acf04090ece41eeb58f2a21c67316bf"}'
# Keep the helper alive until the returned browser disconnects.
exec sleep 10
`, { mode: 0o700 })
    let disconnected
    const session = { on(event, fn) { assert.equal(event, "disconnected"); disconnected = fn } }
    const chromium = { async connectOverCDP(endpoint) {
      assert.equal(endpoint, "ws://127.0.0.1:32189/0acf04090ece41eeb58f2a21c67316bf")
      return session
    } }
    const client = new GuestClient({ port: 6010 })
    assert.equal(await client.localBridge.connectBrowser(chromium, { device: "selected mac", sandboxctl }), session)
    assert.equal(typeof disconnected, "function")
    disconnected()

    await writeFile(sandboxctl, "#!/bin/sh\nprintf '%s\\n' '{\"cdp_url\":\"ws://outside.invalid:8080/0acf04090ece41eeb58f2a21c67316bf\"}'\n",
      { mode: 0o700 })
    await assert.rejects(client.localBridge.connectBrowser(chromium, { device: "selected mac", sandboxctl }), /invalid browser endpoint/)
  } finally {
    await rm(directory, { recursive: true, force: true })
  }
})
