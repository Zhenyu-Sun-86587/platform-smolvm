// Run against the installed Web build in the KVM fixture.
import assert from "node:assert/strict"
import { spawn, execFileSync } from "node:child_process"
import { mkdir, readFile, stat } from "node:fs/promises"
import { join } from "node:path"
import { setTimeout as delay } from "node:timers/promises"

const [chromePath, chromeLibraries, scratch] = process.argv.slice(2)
let input = ""
for await (const chunk of process.stdin) input += chunk
const { origin, cookie, machine, source, target, dropDirectory, completedFile, cancelFile } = JSON.parse(input)
const downloads = join(scratch, "downloads")
const profile = join(scratch, "chromium")
await mkdir(downloads)
const chrome = spawn(chromePath, ["--headless", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer", "--disable-background-networking",
  "--remote-debugging-port=0", "--user-data-dir=" + profile, "about:blank"], {
  env: { ...process.env, LD_LIBRARY_PATH: chromeLibraries }, stdio: ["ignore", "ignore", "inherit"],
})

class EvaluationPending extends Error {}
async function until(label, action, timeout = 12000) {
  const deadline = Date.now() + timeout
  while (Date.now() < deadline) {
    try {
      const result = await action()
      if (result) return result
    } catch (error) {
      if (!(error instanceof EvaluationPending) && error.code !== "ENOENT") throw error
    }
    await delay(100)
  }
  throw new Error("Timed out waiting for " + label)
}

let socket, evaluate
try {
  const port = await until("DevTools", async () => (await readFile(join(profile, "DevToolsActivePort"), "utf8")).split("\n")[0])
  const tabs = await (await fetch("http://127.0.0.1:" + port + "/json/list")).json()
  socket = new WebSocket(tabs.find(tab => tab.type === "page").webSocketDebuggerUrl)
  await new Promise((resolve, reject) => { socket.onopen = resolve; socket.onerror = reject })
  let sequence = 0
  const requests = new Map()
  const transfers = []
  socket.onmessage = ({ data }) => {
    const message = JSON.parse(data)
    if (message.method === "Network.requestWillBeSent" && message.params.request.url.includes("/files/v2/")) {
      const { url, method } = message.params.request
      transfers.push({ url: new URL(url), method })
    }
    requests.get(message.id)?.(message)
  }
  const call = (method, params = {}) => new Promise((resolve, reject) => {
    const id = ++sequence
    requests.set(id, result => {
      requests.delete(id)
      if (result.error) reject(new Error(method + " " + result.error.message))
      else resolve(result.result)
    })
    socket.send(JSON.stringify({ id, method, params }))
  })
  evaluate = async expression => {
    const result = await call("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true })
    if (result.exceptionDetails) throw new EvaluationPending(result.exceptionDetails.text)
    return result.result.value
  }
  const quote = JSON.stringify
  const fileRow = name => "Array.from(document.querySelectorAll('[aria-label=\"Guest file listing\"] button')).find(e => e.title === " + quote(name) + ")"
  const selected = name => evaluate(fileRow(name) + "?.getAttribute('aria-pressed') === 'true'")
  const button = (name, scope = "document") => "Array.from(" + scope + ".querySelectorAll('button')).find(e => !e.disabled && e.textContent.trim() === " + quote(name) + ")"
  const click = (name, scope) => until(name, () => evaluate("(b => { if (b) { b.click(); return true } })(" + button(name, scope) + ")"))
  const key = async (value, code, virtualKey, modifiers = 0) => {
    await call("Input.dispatchKeyEvent", { type: "keyDown", key: value, code, modifiers, windowsVirtualKeyCode: virtualKey })
    await call("Input.dispatchKeyEvent", { type: "keyUp", key: value, code, modifiers, windowsVirtualKeyCode: virtualKey })
  }
  const go = async destination => {
    const address = "document.querySelector('section[aria-labelledby=\"guest-files-title\"] footer code')?.textContent"
    let path = await until("loaded file browser", async () =>
      await evaluate("Boolean(document.querySelector('[aria-label=\"Guest file listing\"][data-loaded=true]'))") && evaluate(address))
    while (path !== destination) {
      const prefix = path === "/" ? path : path + "/"
      let next
      if (destination.startsWith(prefix)) {
        const basename = destination.slice(prefix.length).split("/")[0]
        await until(basename, () => evaluate("(row => { if (row) { row.dispatchEvent(new MouseEvent('dblclick',{bubbles:true})); return true } })(" + fileRow(basename) + ")"))
        next = prefix + basename
      } else {
        const parent = "document.querySelector('button[aria-label=\"Parent directory\"]:enabled')"
        await until("Parent directory", () => evaluate("(b => { if (b) { b.click(); return true } })(" + parent + ")"))
        next = path.slice(0, path.lastIndexOf("/")) || "/"
      }
      await until(next, async () => await evaluate(address) === next)
      path = next
    }
  }
  const choose = async (name, add = false) => {
    await until(name, () => evaluate("(row => { if (row) { row.focus(); row.dispatchEvent(new MouseEvent('click'," +
      "{bubbles:true, ctrlKey:" + add + "})); return true; }})(" + fileRow(name) + ")"))
    await until("selection of " + name, () => selected(name))
  }
  const shortcut = async value => {
    const code = "Key" + value.toUpperCase()
    await key(value, code, code.charCodeAt(3), 2)
  }

  await call("Page.enable")
  await call("Network.enable")
  await call("DOM.enable")
  await call("Page.addScriptToEvaluateOnNewDocument", { source: "Object.defineProperty(window, 'showSaveFilePicker', {value:undefined})" })
  await call("Browser.setDownloadBehavior", { behavior: "allow", downloadPath: downloads })
  const separator = cookie.indexOf("=")
  const stored = await call("Network.setCookie", { name: cookie.slice(0, separator), value: cookie.slice(separator + 1),
    url: origin + "/v1/", path: "/v1", httpOnly: true, sameSite: "Strict" })
  assert.equal(stored.success, true)
  await call("Page.navigate", { url: origin + "/#/machines/" + encodeURIComponent(machine) + "/files" })

  await go(source)
  await choose("alpha")
  await choose("beta", true)
  assert.equal(await selected("alpha"), true)
  await shortcut("c")
  await go(target)
  await click("Paste")
  const overwriteDialog = "Array.from(document.querySelectorAll('[role=dialog]:not([aria-hidden=true])')).find(dialog => " +
    "document.getElementById(dialog.getAttribute('aria-labelledby'))?.textContent === " + quote("Replace existing items?") + ")"
  await click("Replace", overwriteDialog)
  await until("copied files", () => evaluate("Boolean(" + fileRow("alpha") + ") && Boolean(" + fileRow("beta") + ")"))
  assert.equal(await evaluate("document.body.textContent.includes('completed')"), true)

  await go(source)
  await choose("move-me")
  await shortcut("x")
  await go(target)
  await click("Paste")
  await until("moved file", () => evaluate("Boolean(" + fileRow("move-me") + ")"))

  const location = await evaluate("(() => { const e = document.querySelector('[aria-label=\"Guest file listing\"]'); " +
    "e.scrollIntoView({block:'center'}); const r = e.getBoundingClientRect(); return { x:r.left+120,y:r.top+35 }; })()")
  const drag = { ...location, data: { items: [], files: [dropDirectory], dragOperationsMask: 1 } }
  for (const type of ["dragEnter", "dragOver", "drop"]) await call("Input.dispatchDragEvent", { type, ...drag })
  await until("dropped directory", () => evaluate("Boolean(" + fileRow("drop-tree") + ")"), 25000)
  await choose("drop-tree")
  await click("Download")
  const archive = join(downloads, "drop-tree.tar")
  await until("downloaded tar", async () => (await stat(archive)).size, 25000)
  assert.ok(execFileSync("tar", ["-tf", archive], { encoding: "utf8" }).includes("drop-tree/sub/content.txt"))

  await call("Network.emulateNetworkConditions", {
    offline: false, latency: 15, uploadThroughput: 256 << 10, downloadThroughput: 5 << 20,
  })
  const doc = await call("DOM.getDocument")
  const { nodeId } = await call("DOM.querySelector", { nodeId: doc.root.nodeId, selector: "input[type=file]" })
  assert.notEqual(nodeId, 0)
  await call("DOM.setFileInputFiles", { nodeId, files: [completedFile, cancelFile] })
  await click("Replace", overwriteDialog)
  await until("actual upload request", () => transfers.some(({ url, method }) => method === "PUT" && url.pathname.endsWith("/write")), 20000)
  const active = "Array.from(document.querySelectorAll('[aria-label=\"File transfers\"] li')).find(li => " +
    "li.querySelector('strong')?.textContent.includes('cancel.bin'))?.querySelector('code')"
  const activeID = await until("server transfer receipt ID", () => evaluate(active + "?.textContent"))
  const receipt = "/v1/machines/" + machine + "/files/v2/transfers/" + encodeURIComponent(activeID)
  await until("server admitted upload", () => evaluate("fetch(" + quote(receipt) +
    ").then(r => r.ok && r.json()).then(r => r && r.state === 'running')"))
  await click("Cancel transfer")
  await until("cancelled transfer", () => evaluate("document.querySelector('[aria-label=\"File transfers\"]').textContent.includes('cancelled')"), 25000)
  assert.ok(transfers.some(({ url, method }) => method === "DELETE" && url.pathname.endsWith("/transfers/" + activeID)))
  assert.equal(await evaluate("Array.from(document.querySelectorAll('[aria-label=\"File transfers\"] li')).some(li => " +
    "li.textContent.includes('accepted.txt') && li.textContent.includes('completed'))"), true)
  console.log(JSON.stringify({ case: "M08 real Chromium files", cancel_transfer_id: activeID,
    verified: ["multi-select", "copy with overwrite", "cut and paste", "drop directory", "download tar", "cancel admitted upload"] }))
} catch (error) {
  if (evaluate) {
    const view = await evaluate("document.querySelector('[aria-labelledby=\"guest-files-title\"]')?.innerText").catch(() => undefined)
    if (view) console.error(view.slice(0, 2000))
  }
  throw error
} finally {
  socket?.close()
  if (chrome.exitCode === null) chrome.kill()
  await new Promise(resolve => { if (chrome.exitCode === null) chrome.once("exit", resolve); else resolve() })
}
