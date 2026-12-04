# Sandbox Platform Automation

Create a typed project with `sandboxctl run init`. Run the generated
`heartbeat.run.ts` from a machine that has the Sandbox Platform Automation
template installed. The CLI takes the file's absolute path inside the Guest.
For editing on another machine, point `run init --automation-package` and
`--client-package` to the corresponding npm tarballs. Run `npm install` and
`npm run check` in the generated project.

```sh
sandboxctl run /home/sandbox/workspace/heartbeat.run.ts --machine MACHINE
sandboxctl run jobs --machine MACHINE
sandboxctl run logs JOB --follow
```

## Use machine app tools

The platform owner selects an authorized connection for a machine with
`sandboxctl auth composio bind MACHINE TOOLKIT CONNECTION`. Guest commands
also require the existing automatic self grant for `automation.run`.

```sh
sandboxctl guest run tools search authenticated
sandboxctl guest run tools tool github GITHUB_GET_THE_AUTHENTICATED_USER --help
sandboxctl guest run tools tool github GITHUB_GET_THE_AUTHENTICATED_USER --arguments '{}'
```

Scripts can import an app directly from the shared tools package.

```ts
import { github } from "@sandbox-platform/tools/github"

console.log(await github.getTheAuthenticatedUser({}))
```

Run the script in the Guest with `sandboxctl guest run /absolute/path.run.ts`.
Run `sandboxctl guest run tools types` to refresh the definitions in your
home directory for editors using TypeScript's NodeNext or Bundler resolution.
The runner resolves the current catalogue wherever the script is stored.
Revoked or missing machine bindings prevent access to the app.

## Account aliases and events

Tools use the versioned catalogue for an authorized account. Generate a typed
module and import the generated toolkit from your script.

```sh
sandboxctl run auth github --alias work
sandboxctl run toolkit github work --typescript > github.ts
```

```ts
import { platform } from "@sandbox-platform/automation"
import { github } from "./github.ts"

const account = github.scoped("work")
const user = await account.getTheAuthenticatedUser({})
console.log(user, await platform().identity())
```

The generated module describes the method arguments and available event
configurations. Register events with `account.on(account.events.eventName,
configuration, handler)` and schedules with `every("15m", handler)`. A
script that registers neither runs once in the foreground. Tool failures
carry `AutomationError.code` and may include an execution ID for recovery.

`object<T>(name)` retains JSON properties within the machine. Assign a changed
top-level property to persist it. For example, use
`state.items = [...state.items, result]`. Registration code may rerun after
restart, so arrange external writes to tolerate retries.


## Connect to a browser on a local device

Pair the device and enable the local bridge and Chrome sharing in the macOS
menu, or run this on the device with Chrome installed.

```sh
sandboxctl daemon settings --bridge=true --browser=true
sandboxctl daemon start
```

After the owner gives the Guest a self-scoped `local_bridge.read` grant, list
devices with `sandboxctl guest local devices`. Pass the ID or label of the
device that advertises `browser_cdp`.

```ts
import { platform } from "@sandbox-platform/automation"
import { chromium } from "playwright-core"

const browser = await platform().localBridge.connectBrowser(chromium, { device: "my-mac" })
try {
  const page = await browser.contexts()[0].newPage()
  await page.goto("https://example.com")
  console.log(await page.title())
} finally {
  await browser.close()
}
```

Chrome uses a separate profile for the paired device. The connection ends
after two minutes or when the device’s browser sharing or authorization ends.
