import assert from "node:assert/strict"
import { test } from "node:test"
import { BrowserClient, MachineSpecBuilder } from "@sandbox-platform/client/browser"

test("Create, Fork and restore send one isolation setting and preserve empty network overrides", async t => {
  const calls = []
  const client = new BrowserClient("https://platform.invalid", "token", { fetch: async (url, init) => {
    calls.push([url.pathname, JSON.parse(init.body)])
    return Response.json({ operation_id: "op" }, { status: 202 })
  } })
  t.after(() => client.close())
  const intent = { epoch: "epoch", key: "restore-spec" }
  const builder = new MachineSpecBuilder().withEnv({ TASK: "restore" }).isolated()
  await client.machines.spec.create({ name: "independent", isolated: true }, builder, { intent })
  await client.machines.fork("vm", "child", { isolated: false, revision: 3, generation: 2, intent })
  await client.restore("snap_fixed", "restored", { spec: builder, intent })
  await client.snapshots.restore("daily@snap_fixed", "another", { isolated: false, spec: { version: 1, networks: [] }, intent })
  assert.deepEqual(calls, [
    ["/v1/machines", { name: "independent", isolated: true, spec: builder.build() }],
    ["/v1/machines/vm/forks", { child_name: "child", isolated: false, expected_generation: 2 }],
    ["/v1/restores", { snapshot_id: "snap_fixed", name: "restored", spec: builder.build() }],
    ["/v1/restores", { from_snapshot: "daily@snap_fixed", name: "another", isolated: false, spec: { version: 1, networks: [] } }],
  ])
})
