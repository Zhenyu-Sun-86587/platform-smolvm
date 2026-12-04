import assert from "node:assert/strict"
import { test } from "node:test"
import { AutomationError, defineMachineToolkit, defineTool } from "../dist/index.js"

test("machine toolkit sends typed tool arguments to the machine binding", async () => {
  const requests = []
  const key = Symbol.for("@sandbox-platform/automation.runtime")
  globalThis[key] = {
    async tool(request) {
      requests.push(request)
      if (requests.length === 2) throw { code: "COMPOSIO_REAUTH_REQUIRED", message: "Bind the app to this machine" }
      return { matched: true }
    },
  }
  try {
    const github = defineMachineToolkit("github", { readFixture: defineTool("GITHUB_READ_FIXTURE", "schema") })
    assert.deepEqual(await github.readFixture({ name: "fixture" }), { matched: true })
    assert.deepEqual(requests[0], {
      toolkit: "github", alias: undefined, slug: "GITHUB_READ_FIXTURE", schema_hash: "schema",
      machine_scoped: true, args: { name: "fixture" },
    })
    await assert.rejects(github.readFixture({ name: "fixture" }),
      error => error instanceof AutomationError && error.code === "COMPOSIO_REAUTH_REQUIRED")
  } finally {
    delete globalThis[key]
  }
})
