import assert from "node:assert/strict"
import { BrowserClient } from "../../sdk/typescript/dist/index.js"

const client = new BrowserClient(process.env.SANDBOX_URL, process.env.SANDBOX_TOKEN)
try {
  const agents = client.agents
  for (const [provider, canonical] of [["codex", "codex"], ["claude", "claude-code"], ["antigravity", "antigravity"]]) {
    const method = provider === "codex" ? "device_code" : "oauth_pkce"
    const before = await agents.getLogin(provider)
    assert.equal(before.provider, canonical)
    assert.equal(before.connected, false)
    assert.ok(before.supported_methods.includes(method))
    const flow = await agents.startLogin(provider)
    assert.equal(flow.provider, canonical)
    assert.equal(flow.method, method)
    let connected
    if (provider === "codex") {
      const verify = new URL(flow.verification_uri)
      verify.searchParams.set("user_code", flow.user_code)
      assert.equal((await (await fetch(verify)).json()).verified, true)
      connected = await agents.waitForLogin(provider, flow.flow_id, { timeoutMs: 15000 })
    } else {
      const { callback } = await (await fetch(flow.authorize_url)).json()
      connected = await agents.completeLogin(provider, flow.flow_id, callback)
    }
    for (const status of [connected, await agents.getLogin(canonical)]) {
      assert.equal(status.connected, true)
      assert.equal(status.auth_method, method)
      assert.equal(status.account_email, provider + "@example.test")
      assert.ok(!JSON.stringify(status).includes("fixture-refresh"))
    }
    const revoked = await agents.logout(provider)
    assert.equal(revoked.provider, canonical)
    assert.equal(revoked.disconnected, true)
    assert.equal((await agents.getLogin(provider)).connected, false)
  }
} finally {
  client.close()
}
