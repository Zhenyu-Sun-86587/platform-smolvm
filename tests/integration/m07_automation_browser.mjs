import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";

const [binary, origin, machine, job, expectedDescription] = process.argv.slice(2);
assert.ok(binary && origin && machine && job);
let cookie = "";
for await (const chunk of process.stdin) cookie += chunk;
cookie = cookie.trim();
const separator = cookie.indexOf("=");
assert.ok(separator > 0);
const profile = await mkdtemp(join(tmpdir(), "m07-browser-"));
const browser = spawn(binary, ["--headless", "--no-sandbox", "--disable-gpu", "--disable-background-networking",
  "--disable-dev-shm-usage", "--remote-debugging-port=0", "--user-data-dir=" + profile, "about:blank"],
  { stdio: ["ignore", "ignore", "pipe"] });
let browserError = "";
browser.stderr.on("data", chunk => { browserError = (browserError + chunk).slice(-4000); });
const stopped = new Promise(resolve => browser.once("close", resolve));

async function waitFor(check) {
  for (let attempt = 0; attempt < 120; attempt++) {
    const value = await check();
    if (value) return value;
    await delay(150);
  }
  throw new Error("The production Automation page did not reach the expected state");
}

try {
  const port = await waitFor(async () => {
    if (browser.exitCode !== null) throw new Error(browserError || "Chromium exited before opening DevTools");
    const file = await readFile(join(profile, "DevToolsActivePort"), "utf8").catch(() => "");
    return Number(file.split("\n")[0]);
  });
  const targets = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
  const socket = new WebSocket(targets.find(target => target.type === "page").webSocketDebuggerUrl);
  try {
    await new Promise((resolve, reject) => {
      socket.addEventListener("open", resolve, { once: true });
      socket.addEventListener("error", reject, { once: true });
    });
    let seq = 0;
    const waiting = new Map();
    socket.addEventListener("message", event => {
      const message = JSON.parse(event.data);
      const entry = waiting.get(message.id);
      if (!entry) return;
      waiting.delete(message.id);
      if (message.error) entry.reject(new Error(message.error.message));
      else entry.resolve(message.result);
    });
    function command(method, params = {}) {
      const id = ++seq;
      return new Promise((resolve, reject) => {
        waiting.set(id, { resolve, reject });
        socket.send(JSON.stringify({ id, method, params }));
      });
    }
    async function evaluate(expression) {
      const reply = await command("Runtime.evaluate", { expression, returnByValue: true });
      if (reply.exceptionDetails) throw new Error("Automation page expression failed");
      return reply.result.value;
    }
    const set = await command("Network.setCookie", { url: origin + "/v1", path: "/v1",
      name: cookie.slice(0, separator), value: cookie.slice(separator + 1), httpOnly: true });
    assert.equal(set.success, true);
    await command("Page.navigate", { url: origin + "/#/automations/" + job });
    if (expectedDescription) {
      const { summary, explanation, schedule } = JSON.parse(expectedDescription);
      await waitFor(() => evaluate(`
        [...document.querySelectorAll('section[aria-label]')].some(section =>
          section.textContent.includes(${JSON.stringify(summary)})) &&
        [...document.querySelectorAll('section[aria-label]')].some(section =>
          section.textContent.includes(${JSON.stringify(explanation)}) &&
          section.textContent.includes(${JSON.stringify(schedule)}))`));
      console.log("Chromium observed the generated purpose and actual trigger on the Job overview.");
    } else {
      await waitFor(() => evaluate(`document.body.innerText.includes('scheduled.run.ts') &&
        document.body.innerText.includes('30s') && document.body.innerText.includes('sandboxctl run logs ${job}')`));
      await evaluate(`[...document.querySelectorAll('button')].find(x => x.textContent === 'Behaviour').click()`);
      await waitFor(() => evaluate(`document.body.innerText.includes('30s') && /deliveries/i.test(document.body.innerText)`));
      await command("Page.navigate", { url: origin + "/#/machines/" + machine + "/automations" });
      await waitFor(() => evaluate(`document.body.innerText.includes('scheduled.run.ts') &&
        /persistent tasks/i.test(document.body.innerText)`));
      console.log("Chromium observed the live job, schedule, delivery section, log command and ordinary Tasks.");
    }
  } finally {
    socket.close();
  }
} finally {
  browser.kill();
  await stopped;
  await rm(profile, { recursive: true, force: true });
}
