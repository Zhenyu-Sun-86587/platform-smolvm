import assert from "node:assert/strict"
import {
  BrowserClient, fromClaudeComputerCall, fromOpenAIComputerCall, screenshotPoint,
  toClaudeComputerResult, toOpenAIComputerScreenshot,
} from "../../sdk/typescript/dist/index.js"

const machine = process.env.SDK_TEST_DESKTOP_MACHINE
const client = new BrowserClient(process.env.SDK_TEST_ORIGIN, process.env.SDK_TEST_TOKEN)
const capture = { format: "png", scale: 0.25 }
try {
  const viewer = await client.createDesktopSession(machine, "", 60)
  const { desktop_session_id: session } = viewer
  try {
    const socket = await client.desktopSocket(session, AbortSignal.timeout(20_000))
    try {
      socket.binaryType = "arraybuffer"
      const first = await new Promise((resolve, reject) => {
        const timer = setTimeout(() => reject(new Error("No desktop greeting")), 20_000)
        socket.addEventListener("message", event => {
          clearTimeout(timer)
          resolve(event.data)
        }, { once: true })
        socket.addEventListener("close", () => {
          clearTimeout(timer)
          reject(new Error("Desktop disconnected"))
        }, { once: true })
      })
      assert.equal(socket.protocol, "sandbox.rfb.v1")
      assert.equal(new TextDecoder().decode(first.slice(0, 4)), "RFB ")
    } finally {
      socket.close()
    }
  } finally {
    assert.equal((await client.closeDesktopSession(session)).state, "released")
  }

  const computer = client.machines.computer
  const display = await computer.display(machine)
  const shot = await computer.screenshot(machine, capture)
  assert.equal(shot.display_generation, display.display_generation)
  const point = { x: Math.floor(shot.width / 2), y: Math.floor(shot.height / 2) }
  const move = fromOpenAIComputerCall({
    type: "computer_call", call_id: "move", actions: [{ type: "move", ...point }, { type: "screenshot" }],
  }, shot, capture)
  const [moved, captured] = await computer.sequence(machine, shot, move.steps)
  assert.equal(moved.status, "completed")
  assert.equal(captured.status, "completed")
  const after = captured.screenshot
  assert.equal(Buffer.from(after.data, "base64").subarray(0, 8).toString("hex"), "89504e470d0a1a0a")
  assert.equal(toOpenAIComputerScreenshot(move.callId, after).output.image_url, `data:image/png;base64,${after.data}`)
  assert.equal((await computer.receipt(machine, moved.actionId)).status, "completed")
  assert.deepEqual((await computer.action(machine, after, { type: "cursor" })).cursor, screenshotPoint(shot, point))

  const claude = name => fromClaudeComputerCall({ type: "tool_use", toolset_name: "computer", id: name,
    name, input: {} }, after)
  const down = claude("left_mouse_down")
  const up = claude("left_mouse_up")
  try {
    const [pressed] = await computer.sequence(machine, after, down.steps)
    assert.equal(pressed.status, "completed")
  } finally {
    const [released] = await computer.sequence(machine, await computer.display(machine), up.steps)
    assert.equal(released.status, "completed")
    assert.equal((await computer.receipt(machine, released.actionId)).status, "completed")
  }
  const screenshot = await computer.screenshot(machine, capture)
  assert.equal(toClaudeComputerResult(up, { screenshot }).content[0].source.data, screenshot.data)
  console.log("28 TypeScript: RFB connected; PNG, cursor, input and release receipts checked")
} finally {
  client.close()
}
