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
