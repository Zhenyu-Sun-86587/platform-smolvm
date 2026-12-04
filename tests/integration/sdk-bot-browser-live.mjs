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
  const trace = [];
  const tracked = new Set();
  let evaluate;
  const sameOriginPath = value => {
    const address = new URL(value);
    return address.origin === origin.origin ? address.pathname : undefined;
  };
  const header = (headers, name) => Object.entries(headers).find(([key]) => key.toLowerCase() === name)?.[1];
  try {
    await Promise.race([once(socket, "open"), once(socket, "error").then(() => { throw new Error("DevTools connection failed"); })]);
    let seq = 0;
    const requests = new Map();
    socket.addEventListener("message", event => {
      const message = JSON.parse(event.data);
      const eventData = message.params;
      if (message.method === "Network.requestWillBeSent") {
        const path = sameOriginPath(eventData.request.url);
        if (path) {
          tracked.add(eventData.requestId);
          const from = eventData.redirectResponse;
          if (from) trace.push({ redirect: from.status, from: new URL(from.url).pathname, to: path });
          trace.push({ request: eventData.request.method, path });
        }
      }
      if (message.method === "Network.requestWillBeSentExtraInfo") {
        const submittedOrigin = header(eventData.headers, "origin");
        if (tracked.has(eventData.requestId) && submittedOrigin !== undefined) {
          trace.push({ formOrigin: submittedOrigin === origin.origin ? "same-origin" : submittedOrigin === "null" ? "null" : "other" });
        }
      }
      if (message.method === "Network.responseReceived") {
        const { response } = eventData;
        const path = sameOriginPath(response.url);
        if (path) trace.push({
          path, status: response.status, forwarding: header(response.headers, "x-sandbox-forwarding"),
          waking: header(response.headers, "x-sandbox-waking"),
        });
      }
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
    evaluate = async expression => {
      const result = await command("Runtime.evaluate", { expression, returnByValue: true });
      if (result.exceptionDetails) throw new Error(result.exceptionDetails.text);
      return result.result.value;
    };
    await command("Network.enable");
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
    console.log(JSON.stringify({ receipt, browserTrace: trace.slice(-14) }));
  } catch (error) {
    const describePage = '(() => { let code; const body = document.body?.innerText ?? ""; ' +
      'try { code = JSON.parse(body)?.error?.code; } catch {} ' +
      'if (!/^[A-Z_]{2,80}$/.test(code ?? "")) code = ["Invalid browser check request", "Browser check failed"]' +
      '.find(value => body.includes(value)); ' +
      'return { url: location.origin + location.pathname, code, waking: document.title.startsWith("Waking ") }; })()';
    const final = evaluate && await Promise.race([evaluate(describePage).catch(() => undefined), delay(1000)]);
    console.error(JSON.stringify({ browserTrace: trace.slice(-30), final }));
    throw error;
  } finally {
    socket.close();
  }
} finally {
  browser.kill();
  await stopped;
  await rm(profile, { recursive: true, force: true });
}
