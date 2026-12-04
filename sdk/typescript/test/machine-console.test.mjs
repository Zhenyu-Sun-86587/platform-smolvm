import assert from "node:assert/strict"
import { test } from "node:test"
import { BrowserClient } from "@sandbox-platform/client/browser"

test("machine console streams history and new bytes independently of Exec", async () => {
  const page = { incarnation: "boot", next: 10, data: btoa("new!\n"), more: false }
  const client = new BrowserClient("https://platform.invalid", "token", { fetch: async url => {
    if (url.pathname === "/v1/machines/suggest-name") return Response.json({ name: "quiet-ridge" })
    assert.equal(url.pathname, "/v1/machines/m_console/console")
    if (url.searchParams.get("after") === "0") {
      return Response.json({ incarnation: "boot", next: 5, data: btoa("boot\n"), more: true })
    }
    assert.equal(url.searchParams.get("incarnation"), "boot")
    assert.equal(url.searchParams.get("after"), "5")
    if (url.searchParams.get("follow") === "true") {
      return new Response(JSON.stringify(page) + "\n", { headers: { "Content-Type": "application/x-ndjson" } })
    }
    return Response.json(page)
  } })
  const read = async options => {
    const result = []
    for await (const bytes of client.machines.logs("m_console", options)) {
      result.push(new TextDecoder().decode(bytes))
    }
    return result
  }
  assert.equal(await client.machines.suggestAvailableName(), "quiet-ridge")
  assert.deepEqual(await read(), ["boot\n", "new!\n"])
  assert.deepEqual(await read({ follow: true, incarnation: "boot", after: 5 }), ["new!\n"])
})
