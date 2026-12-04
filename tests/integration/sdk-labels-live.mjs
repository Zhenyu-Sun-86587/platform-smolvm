import assert from "node:assert/strict"
import { BrowserClient, PlatformError } from "../../sdk/typescript/dist/index.js"

const matches = process.argv.slice(2)
assert.equal(matches.length, 2)
const client = new BrowserClient(process.env.SDK_TEST_ORIGIN, process.env.SDK_TEST_TOKEN)
const machines = client.machines
try {
  const options = { labels: ["env=preview", "gpu"], limit: 1 }
  const first = await machines.listPage(options)
  assert.deepEqual(first.items.map(row => row.machine_id), matches.slice(0, 1))
  assert.ok(first.next_cursor)
  const last = await machines.listPage({ ...options, cursor: first.next_cursor })
  assert.deepEqual(last.items.map(row => row.machine_id), matches.slice(1))
  assert.ok(!last.next_cursor)
  assert.deepEqual((await Array.fromAsync(machines.list(options))).map(row => row.machine_id), matches)
  console.log("51 TypeScript: combined label selectors match two machines on two pages")

  const id = matches[1]
  const { revision } = await machines.getLabels(id)
  const outcomes = await Promise.allSettled(["winner-a", "winner-b"].map(key =>
    machines.addLabels(id, { [key]: "yes" }, { expected_revision: revision })))
  const success = outcomes.filter(result => result.status === "fulfilled")
  const refused = outcomes.filter(result => result.status === "rejected")
  assert.equal(success.length, 1)
  assert.equal(refused.length, 1)
  const error = refused[0].reason
  assert.ok(error instanceof PlatformError && error.status === 409 && error.code === "REVISION_CONFLICT", error)
  const updated = await machines.removeLabels(id, ["obsolete"], { expected_hash: success[0].value.hash })
  const after = (await machines.get(id)).labels
  assert.deepEqual(after, updated.labels)
  assert.ok(!("obsolete" in after))
  assert.equal(after.env, "preview")
  assert.equal(after.gpu, "")
  assert.equal(after.keep, "yes")
  assert.equal(["winner-a", "winner-b"].filter(key => key in after).length, 1)
  console.log("72 TypeScript: one concurrent write succeeded; one conflicted; unrelated labels survived removal")

  const withoutGPU = await machines.removeLabels(id, ["gpu"], { expected_hash: updated.hash })
  assert.deepEqual((await Array.fromAsync(machines.list(options))).map(row => row.machine_id), matches.slice(0, 1))
  const wrongEnv = await machines.addLabels(id, { gpu: "", env: "prod" }, { expected_hash: withoutGPU.hash })
  assert.deepEqual((await Array.fromAsync(machines.list(options))).map(row => row.machine_id), matches.slice(0, 1))
  await machines.addLabels(id, { env: "preview" }, { expected_hash: wrongEnv.hash })
  console.log("51 TypeScript: removing gpu or changing env independently excludes that machine")
} finally {
  client.close()
}
