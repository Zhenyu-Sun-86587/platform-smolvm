import assert from "node:assert/strict"
import { test } from "node:test"
import { suggestMachineName } from "@sandbox-platform/client/browser"

test("suggests unused two-word names until the palette is exhausted", t => {
  t.mock.method(Math, "random", () => 0)
  const used = new Set()
  for (let i = 0; i < 2500; i++) {
    const name = suggestMachineName(used.values())
    assert.match(name, /^[a-z]+-[a-z]+$/)
    assert.equal(used.has(name), false)
    used.add(name)
  }
  const second = suggestMachineName(used)
  assert.match(second, /-2$/)
  used.add(second)
  assert.equal(suggestMachineName(used), second.replace(/2$/, "3"))
})
