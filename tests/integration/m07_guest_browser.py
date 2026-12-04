"""Exercise detached Playwright and page commands on the real Guest desktop."""

import base64
import json

from managed_system_vsock import wait_for


ROOT = "/tmp/m07-browser"
SITE = "http://127.0.0.1:18057"
SERVER = r"""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

class Site(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        if self.path == "/file":
            self.send_header("Content-Disposition", 'attachment; filename="m07-browser.txt"')
            self.end_headers()
            self.wfile.write(b"browser download proof\n")
            return
        if self.path == "/login":
            self.send_header("Set-Cookie", "m07=known; Max-Age=600; Path=/")
        self.send_header("Content-Type", "text/html; charset=utf-8")
        self.end_headers()
        if self.path == "/profile":
            title = "M07 browser signed in" if "m07=known" in self.headers.get("Cookie", "") else "M07 browser signed out"
        elif self.path == "/isolated":
            title = "M07 Playwright independent window"
        else:
            title = "M07 Guest browser"
        self.wfile.write(("<title>" + title + "</title>"
            '<label for="value">Name</label><input id="value">'
            '<button onclick="document.title = document.querySelector(\'#value\').value">Apply</button>'
            '<a href="/file">Download file</a>').encode())

ThreadingHTTPServer(("127.0.0.1", 18057), Site).serve_forever()
"""

PLAYWRIGHT = r"""
import assert from "node:assert/strict";
import { access, readFile, writeFile } from "node:fs/promises";
import { setTimeout as delay } from "node:timers/promises";
const { chromium } = await import(process.env.PLAYWRIGHT_CORE);
const root = "/tmp/m07-browser";
const base = "http://127.0.0.1:18057";
const browser = await chromium.launch({ channel: "chromium", headless: !process.env.DISPLAY });
try {
  const context = await browser.newContext();
  const page = await context.newPage();
  await page.goto(base + "/profile");
  assert.equal(await page.title(), "M07 browser signed out");
  await page.goto(base + "/isolated");
  await page.getByLabel("Name").fill("M07 independent result");
  await page.getByRole("button", { name: "Apply" }).click();
  assert.equal(await page.title(), "M07 independent result");
  const [download] = await Promise.all([
    page.waitForEvent("download"),
    page.getByRole("link", { name: "Download file" }).click(),
  ]);
  assert.equal(download.suggestedFilename(), "m07-browser.txt");
  assert.equal(await readFile(await download.path(), "utf8"), "browser download proof\n");
  if (process.env.DISPLAY) {
    await writeFile(root + "/visible", String(process.pid));
    for (let i = 0; i < 150; i++) {
      if (await access(root + "/release").then(() => true, () => false)) break;
      await delay(100);
      if (i === 149) throw new Error("Desktop did not observe the independent window");
    }
  }
  await writeFile(root + "/result", JSON.stringify({ download: download.suggestedFilename(), title: await page.title() }));
} finally {
  await browser.close();
}
"""


def verify_guest_browser(platform, machine, ref):
    def guest(args, stdin=None):
        return platform.guest(ref, args, stdin)

    def browser(*args):
        try:
            return json.loads(guest(["/usr/local/bin/sandbox-browser", *args]))
        except RuntimeError:
            diagnostics = guest(["/usr/bin/journalctl", "-u", "sandbox-desktop.service", "-n", "35", "--no-pager"])
            print("Guest desktop controller", diagnostics.decode(errors="replace"), flush=True)
            raise

    def visible(title):
        return guest(["/usr/bin/env", "DISPLAY=:54", "XAUTHORITY=/run/sandbox-desktop/Xauthority",
                      "/usr/bin/xdotool", "search", "--onlyvisible", "--name", title]).decode().strip()

    guest(["/usr/bin/install", "-d", "-m", "0755", ROOT])
    for filename, body in (("site.py", SERVER), ("playwright.mjs", PLAYWRIGHT)):
        guest(["/bin/sh", "-ec", 'cat > "$1"', "m07-browser", f"{ROOT}/{filename}"], body)
    guest(["/usr/bin/systemd-run", "--unit=m07-browser-site", "--property=Type=exec",
           "/usr/bin/python3", f"{ROOT}/site.py"])
    wait_for(lambda: guest(["/usr/bin/python3", "-c", "import urllib.request; urllib.request.urlopen('" + SITE + "')"]) == b"",
             retry=(RuntimeError,))
    guest(["/usr/local/bin/sandbox-playwright", f"{ROOT}/playwright.mjs"])
    assert json.loads(guest(["/bin/cat", f"{ROOT}/result"]))["download"] == "m07-browser.txt"
    guest(["/bin/rm", f"{ROOT}/result"])

    # The opener, the remote Desktop screenshot and the page commands all
    # reach the X11 display owned by the existing desktop service.
    assert browser("open", SITE + "/login")["title"] == "M07 Guest browser"
    browser("fill", "Name", "M07 current desktop window")
    assert browser("click", "Apply")["title"] == "M07 current desktop window"
    window = wait_for(lambda: visible("M07 current desktop window"), retry=(RuntimeError,))
    assert len(window.splitlines()) == 1, window
    screenshot = platform.app(f"machines/{machine}/computer/screenshot", "POST", {"format": "png"}, status=200)
    assert base64.b64decode(screenshot["data"]).startswith(b"\x89PNG\r\n\x1a\n"), screenshot.keys()
    browser("close")
    assert browser("open", SITE + "/profile")["title"] == "M07 browser signed in"

    guest(["/usr/bin/systemd-run", "--unit=m07-browser-isolated", "--property=Type=exec",
           "--setenv=DISPLAY=:54", "--setenv=XAUTHORITY=/run/sandbox-desktop/Xauthority",
           "/usr/local/bin/sandbox-playwright", f"{ROOT}/playwright.mjs"])
    isolated = wait_for(lambda: visible("M07 independent result"), retry=(RuntimeError,))
    assert isolated != window and len(isolated.splitlines()) == 1, isolated
    assert visible("M07 browser signed in") != isolated
    guest(["/usr/bin/touch", f"{ROOT}/release"])
    result = wait_for(lambda: guest(["/bin/cat", f"{ROOT}/result"]), retry=(RuntimeError,))
    assert json.loads(result)["download"] == "m07-browser.txt", result
    browser("close")
    print("Guest desktop browsers", json.dumps({
        "managed_window": window, "independent_window": isolated, "persisted_cookie": True,
        "download": "m07-browser.txt", "desktop_png": True,
    }), flush=True)
