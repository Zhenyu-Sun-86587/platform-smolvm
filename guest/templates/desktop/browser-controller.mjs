import { chmodSync } from 'node:fs';
import { createServer, request } from 'node:http';
import { join } from 'node:path';
import { chromium } from './playwright/index.mjs';

const socketPath = '/run/sandbox-desktop/session/browser.sock';
const startPage = 'file:///usr/share/sandbox-desktop/start.html';
const maximumRequestSize = 16 * 1024;
let context;

async function browser() {
  if (!context) {
    context = await chromium.launchPersistentContext(join(process.env.HOME, '.config/sandbox-browser'), {
      channel: 'chromium', headless: false, timeout: 20_000,
    });
    context.on('close', () => { context = undefined; });
  }
  return context;
}

async function execute(action, args) {
  if (action === 'close' && args.length === 0) {
    await context?.close();
    return {};
  }
  const arity = { open: 1, click: 1, fill: 2, status: 0 };
  if (!Object.hasOwn(arity, action) || args.length !== arity[action]) {
    throw new Error('Usage: sandbox-browser open URL | click TEXT | fill LABEL VALUE | status | close');
  }
  const active = await browser();
  const page = active.pages().at(-1) ?? await active.newPage();
  if (action === 'open') await page.goto(args[0], { timeout: 15_000 });
  if (action === 'click') await page.getByText(args[0], { exact: true }).click({ timeout: 6_000 });
  if (action === 'fill') await page.getByLabel(args[0], { exact: true }).fill(args[1], { timeout: 6_000 });
  return { url: page.url(), title: await page.title() };
}

function serve() {
  // Serialize operations on the shared page. The regular desktop browser
  // remains interactive while commands and the viewer use the same window.
  let pending = Promise.resolve();
  const server = createServer({ requestTimeout: 5_000 }, async (incoming, response) => {
    try {
      if (incoming.method !== 'POST' || incoming.url !== '/') throw new Error('Expected a browser command');
      const chunks = [];
      let size = 0;
      for await (const chunk of incoming) {
        size += chunk.length;
        if (size > maximumRequestSize) throw new Error('Browser command is too large');
        chunks.push(chunk);
      }
      const [action, ...args] = JSON.parse(Buffer.concat(chunks));
      if (!args.every((value) => typeof value === 'string')) throw new Error('Browser arguments must be text');
      const command = pending.then(() => execute(action, args));
      pending = command.catch(() => {});
      response.end(JSON.stringify(await command));
    } catch (error) {
      response.statusCode = 400;
      response.end(JSON.stringify({ error: error.message }));
    }
  });
  process.umask(0o077);
  server.listen(socketPath, () => chmodSync(socketPath, 0o600));
  process.once('SIGTERM', () => {
    server.closeAllConnections();
    server.close(async () => {
      await context?.close();
    });
  });
}

async function invoke(args) {
  let command = args;
  if (args.length === 0) command = ['open', startPage];
  else if (String(args[0]).includes('://') || args[0].startsWith('about:')) command = ['open', ...args];
  const raw = await new Promise((resolve, reject) => {
    const outgoing = request({ socketPath, path: '/', method: 'POST', timeout: 40_000 }, (incoming) => {
      incoming.setEncoding('utf8');
      let result = '';
      incoming.on('data', (chunk) => { result += chunk; });
      incoming.on('end', () => resolve(result));
      incoming.on('error', reject);
    });
    outgoing.on('timeout', () => outgoing.destroy(new Error('Desktop browser command timed out')));
    outgoing.on('error', reject);
    outgoing.end(JSON.stringify(command));
  });
  const response = JSON.parse(raw);
  if (response.error) throw new Error(response.error);
  console.log(raw);
}

if (process.argv[2] === '--serve') {
  serve();
} else {
  try {
    await invoke(process.argv.slice(2));
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
