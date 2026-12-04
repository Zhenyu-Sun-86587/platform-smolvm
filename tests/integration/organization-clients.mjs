import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import { basename, join } from "node:path"

const data = JSON.parse(readFileSync(0, "utf8"))
const [mode] = process.argv.slice(2)
if (mode === "sdk") {
  const { Client } = await import(process.env.ORGANIZATION_TS_SDK)
  const client = new Client(data.origin, data.token)
  const scoped = client.withOrganization(data.primary)
  const ids = async (client) => {
    const machines = []
    for await (const item of client.machines.list()) machines.push(item.machine_id)
    return machines
  }
  try {
    assert.deepEqual(await ids(client), [data.outside])
    assert.ok((await ids(scoped)).includes(data.shared))
    assert.deepEqual(await ids(client), [data.outside])
  } finally {
    scoped.close()
    client.close()
  }
} else if (mode === "web") {
  const { chromium } = await import(process.env.PLAYWRIGHT_CORE)
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM })
  try {
    const login = async () => {
      const page = await browser.newPage()
      await page.addInitScript(() => localStorage.setItem("sandbox.lang", "en"))
      if (process.env.CONSOLE_DIST) {
        const dist = process.env.CONSOLE_DIST
        await page.route(data.origin + "/", route => route.fulfill({ path: join(dist, "index.html") }))
        await page.route(data.origin + "/assets/*", route => {
          const name = basename(new URL(route.request().url()).pathname)
          return /^[\w.-]+$/.test(name) ? route.fulfill({ path: join(dist, "assets", name) }) : route.abort()
        })
      }
      await page.goto(data.origin + "/#/machines")
      await page.getByLabel("Username", { exact: true }).fill(data.username)
      await page.getByLabel("Password", { exact: true }).fill(data.password)
      await page.getByRole("button", { name: "Sign in", exact: true }).click()
      await page.getByText("delegated-private", { exact: true }).first().waitFor()
      return page
    }
    const first = await login(), second = await login()
    await first.getByRole("button", { name: "Workspace account" }).click()
    await first.getByRole("menuitem", { name: data.secondaryName, exact: true }).click()
    await first.getByText("outside-shared", { exact: true }).first().waitFor()
    assert.equal(await first.getByText("delegated-private", { exact: true }).count(), 0)
    await second.reload()
    await second.getByText("delegated-private", { exact: true }).first().waitFor()
    assert.equal(await second.getByText("outside-shared", { exact: true }).count(), 0)
    await second.goto(data.origin + "/#/settings/teams")
    await second.getByRole("heading", { name: "Teams", exact: true }).waitFor()
    assert.equal(await second.getByRole("button", { name: "Create team" }).count(), 0)
  } finally {
    await browser.close()
  }
} else {
  throw new Error("Expected sdk or web mode")
}
