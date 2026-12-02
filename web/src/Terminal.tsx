import { useEffect, useRef, useState } from "react"
import { ArrowLeft, SquareTerminal } from "lucide-react"
import type { Machine } from "../../sdk/typescript/src/index"
import { Terminal as Xterm } from "@xterm/xterm"
import { FitAddon } from "@xterm/addon-fit"
import "@xterm/xterm/css/xterm.css"
import { api, fixtureScene, segment } from "./api"
import { Callout } from "./common"
import type { Actions } from "./main"
import { openInteractiveShell } from "./interactive-shell"
import { t } from "./i18n"
import { machineHref, terminalHref } from "./routes"
import { Button, mobileQuery } from "./ui"
import styles from "./features/console/console.module.css"

function terminalStatus(message: string) {
  if (message.startsWith("Session exited")) return message.replace("Session exited", t("Session exited", "会话已结束"))
  if (message === "Connecting") return t("Connecting", "连接中")
  if (message === "Disconnected") return t("Disconnected", "连接已断开")
  return t("Connected", "已连接")
}

const outputGap = () => "\r\n" + t("[Earlier terminal output is unavailable]", "[较早的终端输出已不可用]")

export default function Terminal({ execId, machine, actions, embedded = false }: { execId?: string; machine: Machine; actions: Actions; embedded?: boolean }) {
  const page = useRef<HTMLDivElement>(null)
  const host = useRef<HTMLDivElement>(null)
  const retry = useRef<() => void>(() => {})
  const [message, setMessage] = useState("Connecting")
  const [error, setError] = useState<unknown>()
  const machineID = machine.machine_id
  const [attempt, setAttempt] = useState(0)
  const launch = useRef({ machine, actions })
  launch.current = { machine, actions }

  useEffect(() => {
    if (execId) return
    let active = true
    const from = location.hash
    setError(undefined)
    // A mount can be replayed before effects settle (e.g. in React StrictMode).
    void Promise.resolve().then(async () => {
      if (!active) return
      const session = await openInteractiveShell(launch.current.machine, launch.current.actions)
      if (active && location.hash === from) location.replace(terminalHref(machineID, session))
    }).catch(cause => { if (active) setError(cause) })
    return () => { active = false }
  }, [execId, machineID, attempt])

  useEffect(() => {
    const viewport = window.visualViewport
    const node = page.current
    if (!viewport || embedded || !node) return
    const resize = () => node.style.setProperty("--console-viewport", viewport.height + "px")
    resize()
    viewport.addEventListener("resize", resize)
    return () => viewport.removeEventListener("resize", resize)
  }, [embedded])

  useEffect(() => {
    if (!host.current || !execId) return
    const root = host.current
    const term = new Xterm({
      fontSize: 13, fontFamily: "'JetBrains Mono', ui-monospace, monospace",
      cursorBlink: true, convertEol: false, scrollback: 3000,
      theme: { background: "#0d0f15", foreground: "#e4e4e7", cursor: "#e4e4e7", selectionBackground: "#3f424a" },
    })
    const fit = new FitAddon()
    term.loadAddon(fit)
    term.open(root)
    const viewport = matchMedia(mobileQuery)
    const resizeScreen = () => { term.options.fontSize = viewport.matches ? 12 : 13; fit.fit() }
    const observer = new ResizeObserver(resizeScreen)
    observer.observe(root)
    resizeScreen()

    if (fixtureScene) {
      const fixtureState = fixtureScene === "terminal-connecting" ? "Connecting"
        : fixtureScene === "terminal-exited" ? "Session exited (0)"
        : fixtureScene === "terminal-reconnect" ? "Disconnected" : "Connected"
      term.write("\x1b[90m" + t("Connecting…", "正在连接…") + "\x1b[0m\r\n")
      if (fixtureState !== "Connecting") term.write("\x1b[1;32msandbox@" + (machine?.name ?? "sandbox") + "\x1b[0m:~/workspace$ \x1b[38;2;224;90;109m▌\x1b[0m")
      if (fixtureScene === "terminal-gap") term.writeln(outputGap())
      setMessage(fixtureState)
      retry.current = () => setMessage("Connected")
      return () => { observer.disconnect(); term.dispose() }
    }

    const abort = new AbortController()
    const path = "execs/" + segment(execId)
    let socket: WebSocket | undefined
    let cursor = 0
    let seq = 0
    let ready = false
    let exited = false
    let connecting = false
    const send = (data: object) => {
      if (ready && socket?.readyState === WebSocket.OPEN) socket.send(JSON.stringify(data))
    }
    const resize = term.onResize(({ cols, rows }) => send({ type: "resize", cols, rows }))
    const input = term.onData(data => {
      if (!ready || socket?.readyState !== WebSocket.OPEN) return
      const bytes = new TextEncoder().encode(data)
      for (let offset = 0; offset < bytes.length; offset += 4096) {
        const part = bytes.subarray(offset, offset + 4096)
        send({ type: "stdin", seq: ++seq, data_base64: btoa(String.fromCharCode(...part)) })
      }
    })
    const connect = async () => {
      if (connecting || exited || socket && socket.readyState < WebSocket.CLOSING) return
      connecting = true
      setError(undefined)
      setMessage("Connecting")
      try {
        if (machineID) {
          const session = await api.get<{ machine_id: string }>(path, abort.signal)
          if (session.machine_id !== machineID) throw new Error(t("This terminal session belongs to another machine.", "此终端会话属于另一台机器。"))
        }
        const ws = await api.browserSocket(
          path + "/attach?cursor=" + cursor, path + "/attach-ticket", "sandbox.terminal.v1", abort.signal
        )
        if (abort.signal.aborted) { ws.close(); return }
        socket = ws
        ws.binaryType = "arraybuffer"
        ws.onmessage = event => {
          if (event.data instanceof ArrayBuffer) {
            cursor += event.data.byteLength
            term.write(new Uint8Array(event.data))
            return
          }
          try {
            const frame = JSON.parse(event.data)
            if (frame.type === "exit") {
              exited = true
              ready = false
              setMessage(frame.exit_code == null ? "Session exited" : `Session exited (${frame.exit_code})`)
            } else if (frame.type === "gap") {
              if (Number.isSafeInteger(frame.to) && frame.to > cursor) cursor = frame.to
              term.writeln(outputGap())
            } else if (frame.type === "error") {
              setError(new Error(frame.message ?? frame.error?.message ?? t("Terminal stream failed", "终端数据流异常")))
            } else if (frame.type === "ready" && Number.isSafeInteger(frame.stdin_seq)) {
              seq = frame.stdin_seq
              ready = true
              setMessage("Connected")
              send({ type: "resize", cols: term.cols, rows: term.rows })
              term.focus()
            }
          } catch { setError(new Error(t("Invalid terminal control frame", "终端控制帧无效"))) }
        }
        ws.onerror = () => { if (!abort.signal.aborted) setError(new Error(t("Terminal connection failed", "终端连接失败"))) }
        ws.onclose = () => {
          ready = false
          if (!abort.signal.aborted && !exited) setMessage("Disconnected")
        }
      } catch (error) {
        if (!abort.signal.aborted) { setError(error); setMessage("Disconnected") }
      } finally {
        connecting = false
      }
    }
    retry.current = () => void connect()
    void connect()
    return () => {
      abort.abort()
      socket?.close()
      observer.disconnect()
      input.dispose()
      resize.dispose()
      term.dispose()
    }
  }, [execId, machineID])

  return <div className={embedded ? styles.terminalEmbed : styles.console} ref={page}>
    <div className={styles.toolbar} data-visible={!embedded || Boolean(error) || message === "Disconnected" || message.startsWith("Session exited") || !execId}>
      <div className={styles.toolbarName}>
        {!embedded && <a href={machineID ? machineHref(machineID, "terminal") : "#/machines"} aria-label={t("Back to terminal sessions", "返回终端会话")}><ArrowLeft size={16}/></a>}
        <SquareTerminal size={16}/><strong>{machine.name}</strong>
      </div>
      <div className={styles.toolbarActions}><span role="status">{execId ? terminalStatus(message) : error ? t("Launch failed", "启动失败") : t("Starting shell…", "正在启动终端…")}</span>
        {execId && message === "Disconnected" && <Button size="sm" onClick={() => retry.current()}>{t("Reconnect", "重新连接")}</Button>}
      </div>
    </div>
    <Callout error={error} />
    {execId ? <div className={styles.screen} ref={host} /> :
      <div className={styles.surface}><div className={styles.overlay}><section className={styles.statusCard}>
        <h2>{error ? t("Couldn’t open the terminal", "终端启动失败") : t("Starting shell…", "正在启动终端…")}</h2>
        {error ? <Button onClick={() => setAttempt(value => value + 1)}>{t("Try again", "重试")}</Button>
          : <p>{t("Connecting to the guest. A sleeping machine may take a moment to wake.", "正在连接客户机。唤醒机器可能需要片刻。")}</p>}
      </section></div></div>}
  </div>
}
