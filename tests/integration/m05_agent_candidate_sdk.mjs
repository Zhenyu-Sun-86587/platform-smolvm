import { BrowserClient } from "../../sdk/typescript/dist/index.js"

const [machineId, sessionId, action, value] = process.argv.slice(2)
const client = new BrowserClient(process.env.SANDBOX_URL, process.env.SANDBOX_TOKEN)
const print = value => console.log(JSON.stringify(value))
try {
  if (action === "run") {
    const result = await client.agents.run(machineId, { input: "fixture hold " + value, request_id: value }, {
      sessionId,
      timeoutMs: 30000,
      onEvent: event => print({ event }),
    })
    print({ result })
  } else if (action === "history") {
    print({ items: await Array.fromAsync(client.agents.history({ machineId, sessionId, since: value })) })
  } else {
    throw new Error("expected run or history")
  }
} finally {
  client.close()
}
