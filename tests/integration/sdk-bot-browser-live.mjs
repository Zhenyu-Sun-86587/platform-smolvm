import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";

const [binary, scratch, pins, url, receipt] = process.argv.slice(2);
const origin = new URL(url);
const profile = await mkdtemp(join(scratch, "bot-chromium-"));
const browser = spawn(binary, [
  "--headless", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--disable-background-networking",
  "--no-proxy-server", "--host-resolver-rules=MAP " + origin.hostname + " 127.0.0.1, MAP challenges.cloudflare.com 127.0.0.1",
  "--ignore-certificate-errors-spki-list=" + pins,
  "--remote-debugging-port=0", "--user-data-dir=" + profile, "about:blank",
], { stdio: ["ignore", "ignore", "pipe"] });
let stderr = "";
let launchError;
browser.stderr.on("data", chunk => { stderr = (stderr + chunk).slice(-4000); });
browser.once("error", error => { launchError = error; });
const stopped = new Promise(resolve => browser.once("close", resolve));

async function waitFor(label, check) {
  const deadline = Date.now() + 18000;
  while (Date.now() < deadline) {
    if (launchError) throw launchError;
    if (browser.exitCode !== null) throw new Error(stderr || "Chromium exited");
    if (await check()) return;
    await delay(100);
  }
  throw new Error("Timed out waiting for " + label);
}

try {
  let port;
  await waitFor("DevTools", async () => {
    const file = await readFile(join(profile, "DevToolsActivePort"), "utf8").catch(error => {
      if (error.code !== "ENOENT") throw error;
      return "";
    });
    port = Number(file.split("\n")[0]);
    return port > 0;
  });
  const pages = await (await fetch("http://127.0.0.1:" + port + "/json/list")).json();
  const socket = new WebSocket(pages.find(page => page.type === "page").webSocketDebuggerUrl);
  try {
    await Promise.race([once(socket, "open"), once(socket, "error").then(() => { throw new Error("DevTools connection failed"); })]);
    let seq = 0;
    const requests = new Map();
    socket.addEventListener("message", event => {
      const message = JSON.parse(event.data);
      const finish = requests.get(message.id);
      if (finish) {
        requests.delete(message.id);
        finish(message);
      }
    });
    function command(method, params = {}) {
      return new Promise((resolve, reject) => {
        const id = ++seq;
        requests.set(id, reply => reply.error ? reject(new Error(reply.error.message)) : resolve(reply.result));
        socket.send(JSON.stringify({ id, method, params }));
      });
    }
    async function evaluate(expression) {
      const result = await command("Runtime.evaluate", { expression, returnByValue: true });
      if (result.exceptionDetails) throw new Error(result.exceptionDetails.text);
      return result.result.value;
    }
    await command("Page.navigate", { url });
    await waitFor("the real challenge page and controlled widget", () => evaluate(
      "document.querySelector('h1')?.textContent === 'Browser check' && " +
      "Boolean(document.querySelector('form[action=\"/.sandbox/bot\"] input[name=\"cf-turnstile-response\"]'))",
    ));
    await evaluate("document.querySelector('form[action=\"/.sandbox/bot\"] button').click()");
    await waitFor("the redirected Guest response", () => evaluate(
      "location.href === " + JSON.stringify(url) + " && document.body?.innerText.trim() === " + JSON.stringify(receipt),
    ));
    const { cookies } = await command("Network.getCookies", { urls: [url] });
    const cookie = cookies.find(item => item.name === "__Host-sandbox-bot");
    assert.ok(cookie?.secure && cookie.httpOnly && cookie.sameSite === "Lax" && cookie.domain === origin.hostname && cookie.path === "/");
    console.log("Chromium completed the default HTTPS form and read " + receipt);
  } finally {
    socket.close();
  }
} finally {
  browser.kill();
  await stopped;
  await rm(profile, { recursive: true, force: true });
}
