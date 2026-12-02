import { t } from "./i18n"
import { useCallback, useEffect, useRef, useState } from "react"
import { ArrowLeft, Grid2X2, Ellipsis } from "lucide-react"
import type { Mutation, Machine, Service } from "../../sdk/typescript/src/index"
import { PlatformError, UnknownWriteError } from "../../sdk/typescript/src/errors"
import type RFB from "@novnc/novnc"
import { label, Callout, machinePowerState, str, time } from "./common"
import { api, fixtureScene, segment, useCollection } from "./api"
import { machineHref } from "./routes"
import { Button } from "./ui"
import { DesktopLauncher } from "./features/console/DesktopLauncher"
import { bindViewerKeys, computer, releaseViewerOnExit } from "./features/console/desktop-connection"
import type { ViewerSession } from "./features/console/desktop-connection"
import { useDesktopDisplay } from "./features/console/useDesktopDisplay"
import { useDesktopDrop } from "./features/console/useDesktopDrop"
import styles from "./features/console/console.module.css"

export default function Desktop(props: { machine: Machine; revision: number; embedded?: boolean }) {
  return fixtureScene ? <DesktopFixture machine={props.machine} scene={fixtureScene} /> : <RemoteDesktop {...props} />
}

function currentViewer(session: ViewerSession) {
  return session.state === "active" && Date.parse(session.expires_at) > Date.now()
}

function RemoteDesktop({ machine, revision, embedded = false }: { machine: Machine; revision: number; embedded?: boolean }) {
  const id = machine.machine_id
  const base = "machines/" + segment(id)
  const managed = String(machine.desktop_profile) === "computer-use-v1"
  const services = useCollection<Service>(base + "/services", revision)
  const sessions = useCollection<ViewerSession>(base + "/desktop-sessions", revision)
  const targets = services.items?.filter(item => item.protocol === "vnc" && item.enabled !== false && !item.public_host && !item.public_port &&
    (!managed || item.guest_port === 5900)) ?? []
  const [selection, setSelection] = useState("")
  const target = targets.find(item => item.service_id === selection) ?? targets[0]
  const [session, setSession] = useState<ViewerSession>()
  const [connection, setConnection] = useState(0)
  const [state, setState] = useState("Disconnected")
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>()
  const [fields, setFields] = useState<string[]>([])
  const [launcher, setLauncher] = useState(false)
  const [guestClipboard, setGuestClipboard] = useState<string>()
  const [clipboardNotice, setClipboardNotice] = useState("")
  const [renewalNotice, setRenewalNotice] = useState("")
  const [frameReady, setFrameReady] = useState(false)
  const [fullscreen, setFullscreen] = useState(false)
  const surface = useRef<HTMLDivElement>(null)
  const viewer = useRef<RFB | null>(null)
  const lease = useRef<{ session: ViewerSession; epoch: string } | undefined>(undefined)
  const createIntent = useRef<{ key: string; intent: Mutation } | undefined>(undefined)
  const autoAttempted = useRef(false)
  const mounted = useRef(false)
  const mutating = useRef(false)
  const leaseId = session?.desktop_session_id
  const connecting = state === "Connecting"
  const connected = state === "Connected"
  const otherViewer = managed && sessions.items?.some(item => item.desktop_session_id !== leaseId &&
    item.service_id === target?.service_id && item.binding_generation === machine.binding_generation && currentViewer(item))
  const canReconnect = Boolean(session && session.service_id === target?.service_id && currentViewer(session))
  const { display, resizeError } = useDesktopDisplay(id, connected && managed ? session : undefined, surface)
  const { drop, dragOver, panel } = useDesktopDrop(id, connected && managed ? session : undefined)

  const disconnect = useCallback((reason: string) => {
    setFrameReady(false)
    setConnection(0)
    setState(reason)
    setFields([])
    setLauncher(false)
    setGuestClipboard(undefined)
    setClipboardNotice("")
    setRenewalNotice("")
  }, [])

  function openSession(next: ViewerSession, epoch: string) {
    lease.current = { session: next, epoch }
    setSession(next)
    setFrameReady(false)
    setConnection(value => value + 1)
    setState("Connecting")
  }

  async function connect() {
    if (!target || mutating.current) return
    mutating.current = true
    setBusy(true)
    setError(undefined)
    try {
      if (canReconnect && lease.current) {
        openSession(lease.current.session, lease.current.epoch)
        return
      }
      const latest = await api.getMachine(id)
      if (!mounted.current) return
      const key = JSON.stringify([id, latest.binding_generation, latest.revision, target.service_id, target.revision])
      const intent = createIntent.current?.key === key ? createIntent.current.intent : await api.intent()
      createIntent.current = { key, intent }
      const next = await api.createDesktopSession(id, target.service_id, undefined, {
        revision: latest.revision, generation: latest.binding_generation, intent,
      })
      createIntent.current = undefined
      if (!mounted.current) {
        void releaseViewerOnExit(next.desktop_session_id, intent.epoch)
        return
      }
      if (lease.current && lease.current.session.desktop_session_id !== next.desktop_session_id) {
        void releaseViewerOnExit(lease.current.session.desktop_session_id, lease.current.epoch)
      }
      openSession(next, intent.epoch)
    } catch (problem) {
      if (!(problem instanceof UnknownWriteError)) createIntent.current = undefined
      if (mounted.current) setError(problem)
    } finally {
      mutating.current = false
      if (mounted.current) setBusy(false)
    }
  }

  async function close() {
    if (!leaseId || mutating.current) return
    mutating.current = true
    setBusy(true)
    setError(undefined)
    disconnect("Disconnected")
    try {
      await api.closeDesktopSession(leaseId)
      setState("Session closed")
      lease.current = undefined
      setSession(undefined)
    } catch (problem) {
      setError(problem)
    } finally {
      mutating.current = false
      setBusy(false)
    }
  }

  useEffect(() => {
    mounted.current = true
    function exit() {
      mounted.current = false
      viewer.current?.disconnect()
      const active = lease.current
      lease.current = undefined
      if (active) void releaseViewerOnExit(active.session.desktop_session_id, active.epoch)
    }
    function restore() {
      mounted.current = true
      if (!lease.current) {
        setSession(undefined)
        disconnect("Disconnected")
      }
    }
    window.addEventListener("pagehide", exit)
    window.addEventListener("pageshow", restore)
    return () => {
      exit()
      window.removeEventListener("pagehide", exit)
      window.removeEventListener("pageshow", restore)
    }
  }, [disconnect])

  useEffect(() => {
    if (autoAttempted.current || !target || !sessions.items || embedded) return
    autoAttempted.current = true
    if (!sessions.items.some(item => item.service_id === target.service_id && currentViewer(item))) void connect()
  }, [target, sessions.items, embedded])

  useEffect(() => {
    if (!leaseId) return
    const request = new AbortController()
    let timer: number | undefined
    let renewal: Mutation | undefined
    let retryRenewAt = 0
    let nextRenewAt = Date.now() + 300_000
    let knownExpiry = Date.parse(lease.current?.session.expires_at ?? "")
    const observe = (remote: ViewerSession) => {
      const active = lease.current
      if (!active || active.session.desktop_session_id !== leaseId || request.signal.aborted) return false
      if (!currentViewer(remote)) {
        const reason = remote.end_reason === "taken_over" ? "Another viewer took over"
          : Date.parse(remote.expires_at) <= Date.now() ? "Session expired" : "Session ended"
        lease.current = undefined
        setSession(undefined)
        disconnect(reason)
        return false
      }
      if (remote.revision !== active.session.revision || remote.expires_at !== active.session.expires_at) {
        lease.current = { session: remote, epoch: active.epoch }
        setSession(remote)
      }
      const expiry = Date.parse(remote.expires_at)
      if (expiry > knownExpiry) {
        renewal = undefined
        nextRenewAt = Date.now() + Math.min(300_000, Math.max(1000, (expiry - Date.now()) / 2))
        setRenewalNotice("")
      }
      knownExpiry = expiry
      return true
    }
    async function watch() {
      if (request.signal.aborted || !lease.current) return
      const signal = AbortSignal.any([request.signal, AbortSignal.timeout(6000)])
      try {
        const remote = await computer.viewer(leaseId!, signal)
        if (!observe(remote)) return
        const due = Math.min(knownExpiry - 60_000, nextRenewAt)
        if (connected && Date.now() >= due && Date.now() >= retryRenewAt) {
          try {
            renewal ??= await api.intent(signal)
            const renewed = await computer.renewViewer(leaseId!, { intent: renewal, signal })
            if (!observe(renewed)) return
            renewal = undefined
            nextRenewAt = Date.now() + Math.min(300_000, Math.max(1000, (knownExpiry - Date.now()) / 2))
            setRenewalNotice("")
          } catch (problem) {
            if (request.signal.aborted) return
            if (!(problem instanceof UnknownWriteError)) renewal = undefined
            retryRenewAt = Date.now() + 5000
            setRenewalNotice("Could not renew the viewer. Retrying.")
          }
        }
      } catch (problem) {
        if (request.signal.aborted) return
        if (knownExpiry <= Date.now() || problem instanceof PlatformError && [403, 404].includes(problem.status)) {
          lease.current = undefined
          setSession(undefined)
          disconnect(knownExpiry <= Date.now() ? "Session expired" : "Session ended")
          return
        }
      }
      if (!request.signal.aborted) timer = window.setTimeout(watch, 2500)
    }
    void watch()
    return () => { request.abort(); clearTimeout(timer) }
  }, [leaseId, connected, disconnect])

  useEffect(() => {
    if (!session || !leaseId) return
    const later = machine.binding_generation > session.binding_generation ||
      machine.binding_generation === session.binding_generation && (machine.binding?.execution_epoch ?? 0) > session.execution_epoch
    if (later) {
      if (lease.current) void releaseViewerOnExit(leaseId, lease.current.epoch)
      lease.current = undefined
      setSession(undefined)
      disconnect("Machine execution changed")
    }
  }, [session, leaseId, machine.binding_generation, machine.binding?.execution_epoch, disconnect])

  useEffect(() => {
    if (!leaseId || !connection || !surface.current) return
    const target = surface.current
    const request = new AbortController()
    let closing = false
    let socket: WebSocket | undefined
    let rfb: RFB | undefined
    let unbind: (() => void) | undefined
    void (async () => {
      try {
        const { default: Viewer } = await import("@novnc/novnc")
        socket = await api.desktopSocket(leaseId, request.signal)
        if (request.signal.aborted) { socket.close(); return }
        rfb = new Viewer(target, socket)
        viewer.current = rfb
        rfb.scaleViewport = true
        rfb.resizeSession = true
        rfb.background = "transparent"
        afterFirstFrame(rfb, () => {
          if (!request.signal.aborted) setFrameReady(true)
        })
        unbind = bindViewerKeys(target, rfb, managed ? () => setLauncher(true) : undefined)
        rfb.addEventListener("connect", () => {
          if (request.signal.aborted) return
          setState("Connected")
          rfb?.focus()
        })
        rfb.addEventListener("disconnect", () => {
          if (!request.signal.aborted && !closing) disconnect("Disconnected")
        })
        rfb.addEventListener("securityfailure", () => {
          if (!request.signal.aborted) setError(new Error(t("The VNC server rejected authentication.")))
        })
        rfb.addEventListener("credentialsrequired", event => {
          if (request.signal.aborted) return
          const kinds = (event as CustomEvent<{ types: string[] }>).detail.types
          setFields(kinds.filter(kind => ["username", "password", "target"].includes(kind)))
        })
        rfb.addEventListener("clipboard", event => {
          if (request.signal.aborted) return
          const text = (event as CustomEvent<{ text: string }>).detail.text
          setGuestClipboard(text)
          setClipboardNotice("Guest clipboard available")
        })
      } catch (problem) {
        if (!request.signal.aborted) { setError(problem); disconnect("Disconnected") }
      }
    })()
    return () => {
      closing = true
      unbind?.()
      rfb?.disconnect()
      request.abort()
      if (socket && socket.readyState < WebSocket.CLOSING) socket.close()
      viewer.current = null
    }
  }, [leaseId, connection, managed, disconnect])

  useEffect(() => {
    if (viewer.current) viewer.current.resizeSession = !display?.held
  }, [connected, display?.held])

  useEffect(() => {
    const changed = () => setFullscreen(Boolean(document.fullscreenElement))
    document.addEventListener("fullscreenchange", changed)
    return () => document.removeEventListener("fullscreenchange", changed)
  }, [])

  async function toggleFullscreen() {
    try {
      if (document.fullscreenElement) await document.exitFullscreen()
      else await document.documentElement.requestFullscreen()
    } catch { setClipboardNotice("Fullscreen is unavailable.") }
  }

  const preparing = !embedded && !autoAttempted.current && !services.error && !sessions.error &&
    (!services.items || Boolean(target && (!sessions.items || !otherViewer)))
  const awaitingFrame = preparing || busy && !connected || connecting || connected && !frameReady
  const loadApps = useCallback((signal: AbortSignal) => computer.apps(id, signal), [id])
  const startApp = useCallback((app: string, signal: AbortSignal) => {
    if (!connected || !leaseId) throw new Error(t("Connect a desktop viewer before launching an app."))
    return computer.launchViewerApp(leaseId, app, signal)
  }, [leaseId, connected])

  useEffect(() => {
    if (!managed || launcher) return
    function shortcut(event: KeyboardEvent) {
      if (!(event.ctrlKey || event.metaKey) || event.key.toLowerCase() !== "k") return
      event.preventDefault()
      setLauncher(true)
    }
    window.addEventListener("keydown", shortcut)
    return () => window.removeEventListener("keydown", shortcut)
  }, [managed, launcher])

  async function clipboard(direction: "guest" | "host") {
    const current = viewer.current
    try {
      if (direction === "guest") {
        const text = await navigator.clipboard.readText()
        if (current && current === viewer.current) {
          current.clipboardPasteFrom(text)
          setClipboardNotice("Host clipboard sent to Guest")
        }
      } else if (guestClipboard !== undefined) {
        await navigator.clipboard.writeText(guestClipboard)
        setClipboardNotice("Guest clipboard copied to host")
      }
      current?.focus()
    } catch {
      setClipboardNotice("The browser did not grant clipboard access.")
    }
  }

  return <div className={embedded ? styles.desktopEmbed : `${styles.console} ${styles.remoteDesktop}`}>
    <DesktopHeading machine={machine} embedded={embedded} />
    {managed && <LaunchPill open={() => setLauncher(true)} />}
    <details className={styles.viewerMenu}><summary aria-label={t("Desktop controls")}><i data-connected={connected} /><Ellipsis size={15} /></summary>
      <div><strong>{busy && !connected ? t("Connecting") : t(state)}</strong>
        {display && <span>{display.width} × {display.height}</span>}
        {connected && <><Button size="sm" onClick={() => void clipboard("guest")}>{t("Send host clipboard")}</Button>
          <Button size="sm" disabled={guestClipboard === undefined} onClick={() => void clipboard("host")}>{t("Copy Guest clipboard")}</Button></>}
        {document.fullscreenEnabled && <Button size="sm" onClick={() => void toggleFullscreen()}>{t(fullscreen ? "Exit fullscreen" : "Fullscreen")}</Button>}
        {canReconnect && <Button size="sm" disabled={busy || connecting} onClick={() => void connect()}>{t("Reconnect")}</Button>}
        {leaseId && <Button onClick={() => void close()} disabled={busy} size="sm">{t("End session")}</Button>}
      </div>
    </details>
    <div className={styles.surface} onDragOver={dragOver} onDrop={drop}>
      <div ref={surface} className={styles.desktopView} data-frame-ready={frameReady} aria-label={t("Remote desktop")} />
      {awaitingFrame && fields.length === 0 && error == null && <div className={styles.overlay}>
        <p className={styles.desktopStatus}>{t("Starting desktop… (a sleeping machine may take a few seconds to wake)")}</p>
      </div>}
      {(!awaitingFrame && !connected || fields.length > 0 || error != null) && <div className={styles.overlay}><div className={styles.statusCard}>
        <Callout error={error || services.error || sessions.error}/>
        <h2>{connecting ? t("Connecting to desktop") : connected ? t("Desktop connection") : t("Connect to desktop")}</h2>
        <p>{services.items ? target ? t(`Machine ${machinePowerState(machine)}`, `机器状态：${label(machinePowerState(machine) ?? "unknown")}`) : machine.desktop_profile ? t("No private VNC service is configured.") : t("Choose a desktop-enabled template when creating a machine to use its Linux desktop.", "新建机器时选择支持桌面的模板，即可使用 Linux 图形桌面。")
          : services.error ? t("Could not load the machine services.") : t("Checking published services…")}</p>
        {services.items && !target && machine.desktop_profile && <a href={machineHref(id, "networking")}>{t("View networking")}</a>}
        {targets.length > 1 && <label className="field"><span>{t("VNC service")}</span>
          <select value={target?.service_id} disabled={busy || connecting || connected} onChange={event => setSelection(event.target.value)}>
            {targets.map(item => <option key={item.service_id} value={item.service_id}>{item.name}</option>)}
          </select>
        </label>}
        {session && <p>{t("Expires")} {time(session.expires_at)}</p>}
        {target && !connecting && !connected && <Button variant="primary" onClick={() => void connect()} disabled={busy}>
          {busy ? t("Opening…") : canReconnect ? t("Reconnect") : otherViewer || state === "Another viewer took over" ? t("Take over") : t("Connect")}
        </Button>}
        {fields.length > 0 && <form onSubmit={event => {
          event.preventDefault()
          const values = new FormData(event.currentTarget)
          viewer.current?.sendCredentials(Object.fromEntries(fields.map(name => [name, str(values, name)])))
          setFields([])
        }}>
          {fields.map(name => <label key={name} className="field"><span>{name === "target" ? t("VNC target") : t(name === "username" ? "Username" : "Password")}</span>
            <input name={name} type={name === "password" ? "password" : "text"} required />
          </label>)}
          <Button type="submit">{t("Authenticate")}</Button>
        </form>}
      </div></div>}
      {connected && (clipboardNotice || renewalNotice || resizeError != null) && <div className={styles.desktopNotice} role="status">
        {[t(renewalNotice), resizeError != null ? t("Guest resize failed. The viewer is scaling the current display.") : "", t(clipboardNotice)]
          .filter(Boolean).join(" ")}
      </div>}
      {panel}
    </div>
    {managed && <DesktopLauncher open={launcher} onOpenChange={setLauncher} loadApps={loadApps} startApp={startApp}/>}
  </div>
}

// noVNC 1.7 emits "connect" before any pixels arrive. Wait for a complete
// update containing a decoded data rectangle and for its draw queue to drain.
function afterFirstFrame(rfb: RFB, ready: () => void) {
  const decode = rfb._handleDataRect
  const update = rfb._framebufferUpdate
  let decoded = false
  rfb._handleDataRect = function () {
    const complete = decode.call(this)
    decoded ||= complete
    return complete
  }
  rfb._framebufferUpdate = function () {
    const complete = update.call(this)
    if (complete && decoded) {
      this._handleDataRect = decode
      this._framebufferUpdate = update
      void this._display.flush().then(ready)
    }
    return complete
  }
}

function DesktopHeading({ machine, embedded }: { machine: Machine; embedded?: boolean }) {
  return <div className={styles.desktopHeading}>
    {!embedded && <a href={machineHref(machine.machine_id)} aria-label={t("Back to machine") + " · " + machine.name}><ArrowLeft size={14}/><span>{machine.name}</span></a>}
    {embedded && <strong>{machine.name}</strong>}
  </div>
}

function LaunchPill({ open }: { open: () => void }) {
  return <div className={styles.launchStrip}><button type="button" onClick={open}><Grid2X2 size={14} />{t("Launch")}<kbd>⌘K</kbd></button></div>
}

function DesktopFixture({ machine, scene }: { machine: Machine; scene: string }) {
  const loading = scene === "32"
  const disconnected = scene === "desktop-disconnected"
  const [open, setOpen] = useState(["34", "39", "40", "launcher-failed"].includes(scene))
  useEffect(() => {
    if (open || disconnected) return
    function shortcut(event: KeyboardEvent) {
      if (!(event.ctrlKey || event.metaKey) || event.key.toLowerCase() !== "k") return
      event.preventDefault()
      setOpen(true)
    }
    window.addEventListener("keydown", shortcut)
    return () => window.removeEventListener("keydown", shortcut)
  }, [open, disconnected])

  return <div className={`${styles.console} ${styles.remoteDesktop}`}>
    <DesktopHeading machine={machine} />
    {!disconnected && <LaunchPill open={() => setOpen(true)} />}
    <div className={`${styles.surface} ${styles.officeFixture}`} data-loading={loading}>
      {(loading || disconnected) && <div className={styles.overlay}><p className={styles.desktopStatus}>
        {loading ? t("Starting desktop… (a sleeping machine may take a few seconds to wake)") : t("The guest display connection has ended.")}
      </p></div>}
    </div>
    <DesktopLauncher open={open} onOpenChange={setOpen} scene={scene} />
  </div>
}
