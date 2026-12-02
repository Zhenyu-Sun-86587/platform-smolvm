import { t } from "../../i18n"
import { useEffect, useRef, useState } from "react"
import { FolderClosed, Globe2, SquareTerminal } from "lucide-react"
import * as Dialog from "@radix-ui/react-dialog"
import type { ComputerApp } from "../../../../sdk/typescript/src/computer"
import { Callout } from "../../common"
import { Skeleton } from "../../ui"
import styles from "./console.module.css"

const fixtureApps = [
  { id: "browser", name: "Browser" },
  { id: "terminal", name: "Terminal" },
  { id: "files", name: "Files" },
]

type LauncherProps = { open: boolean; onOpenChange: (open: boolean) => void } & (
  { scene: string } |
  { loadApps: (signal: AbortSignal) => Promise<ComputerApp[]>; startApp: (id: string, signal: AbortSignal) => Promise<unknown> }
)

const categories = [
  { name: "Browser", icon: Globe2, match: /browser|firefox|chromium|chrome/i },
  { name: "Terminal", icon: SquareTerminal, match: /terminal|xterm/i },
  { name: "Files", icon: FolderClosed, match: /file.?manager|thunar|pcmanfm|\bfiles\b/i },
]
function curated(apps: ComputerApp[]) {
  const safe = apps.filter(app => !/imagemagick|x11vnc|bulk.?rename|(?:file.?manager|thunar).*settings|uxterm|vim/i.test(app.id + " " + app.name))
  return categories.flatMap(category => {
    const app = safe.find(app => category.match.test(app.id + " " + app.name))
    return app ? [{ ...app, name: t(category.name), iconComponent: category.icon }] : []
  })
}

export function DesktopLauncher(props: LauncherProps) {
  const { open, onOpenChange } = props
  const scene = "scene" in props ? props.scene : undefined
  const loadApps = "loadApps" in props ? props.loadApps : undefined
  const startApp = "startApp" in props ? props.startApp : undefined
  const [search, setSearch] = useState(scene === "40" ? "no-match" : "")
  const [highlight, setHighlight] = useState(0)
  const [starting, setStarting] = useState("")
  const [remote, setRemote] = useState<ComputerApp[]>()
  const [error, setError] = useState<unknown>()
  const lastFocus = useRef<HTMLElement | null>(null)
  const startRequest = useRef<AbortController | undefined>(undefined)
  const loading = scene === "34" || Boolean(loadApps && !remote && !error)
  const apps = curated(scene ? fixtureApps : remote ?? [])
  const matches = loading ? [] : apps.filter(app => app.name.toLowerCase().includes(search.toLowerCase().trim()))

  useEffect(() => {
    if (!open || !loadApps) return
    const request = new AbortController()
    setRemote(undefined)
    setError(undefined)
    setSearch("")
    setHighlight(0)
    void loadApps(request.signal).then(items => {
      if (!request.signal.aborted) setRemote(items)
    }, problem => {
      if (!request.signal.aborted) setError(problem)
    })
    return () => {
      request.abort()
      startRequest.current?.abort()
      startRequest.current = undefined
      setStarting("")
    }
  }, [open, loadApps])

  useEffect(() => {
    if (!scene || !starting) return
    const timer = setTimeout(() => {
      setStarting("")
      if (scene !== "launcher-failed") onOpenChange(false)
    }, 850)
    return () => clearTimeout(timer)
  }, [starting, scene, onOpenChange])

  async function start(app: ComputerApp) {
    if (starting || startRequest.current) return
    setStarting(app.id)
    if (!startApp) return
    setError(undefined)
    const request = new AbortController()
    startRequest.current = request
    try {
      await startApp(app.id, request.signal)
      if (!request.signal.aborted) onOpenChange(false)
    } catch (problem) {
      if (!request.signal.aborted) setError(problem)
    } finally {
      if (startRequest.current === request) {
        startRequest.current = undefined
        setStarting("")
      }
    }
  }

  return <Dialog.Root open={open} onOpenChange={onOpenChange}>
    <Dialog.Portal><Dialog.Overlay className={styles.launcherOverlay} />
    <Dialog.Content className={styles.launcherModal} data-live={Boolean(loadApps)} aria-describedby={undefined}
      onOpenAutoFocus={() => { lastFocus.current = document.activeElement as HTMLElement | null }}
      onCloseAutoFocus={event => { event.preventDefault(); lastFocus.current?.focus() }} onKeyDown={event => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault()
        event.stopPropagation()
        onOpenChange(false)
        return
      }
      if (!matches.length || starting) return
      if (event.key === "ArrowRight" || event.key === "ArrowDown") setHighlight((highlight + 1) % matches.length)
      else if (event.key === "ArrowLeft" || event.key === "ArrowUp") setHighlight((highlight + matches.length - 1) % matches.length)
      else if (event.key === "Enter") void start(matches[highlight % matches.length])
      else return
      event.preventDefault()
    }}>
      <Dialog.Title className="sr-only">{t("Launch an app")}</Dialog.Title>
      <input aria-label={t("Find an app")} placeholder={t("Launch an app…")} value={search}
        onChange={event => { setSearch(event.target.value); setHighlight(0) }} />
      {loading ? <div className={styles.appGrid} role="status" aria-label={t("Loading apps")}>
        {[0, 1, 2].map(index => <div className={styles.appPlaceholder} key={index}><Skeleton /><Skeleton /></div>)}
      </div> : matches.length ? <div className={styles.appGrid}>{matches.map((app, index) => {
        const Icon = app.iconComponent
        return <button type="button" key={app.id} className={styles.appTile} data-highlighted={index === highlight} disabled={Boolean(starting)}
          onMouseEnter={() => setHighlight(index)} onFocus={() => setHighlight(index)} onClick={() => void start(app)}>
          <span className={styles.appIcon}><Icon size={20}/></span><span>{starting === app.id ? t("Starting…") : app.name}</span>
        </button>
      })}</div> : !error ? <p role="status">{!apps.length ? t("No apps are available.") : t("No matching apps.")}</p> : null}
      <Callout error={error}/>
      {scene === "launcher-failed" && !starting && <p role="alert">{t("The guest did not start the requested app.")}</p>}
    </Dialog.Content></Dialog.Portal>
  </Dialog.Root>
}
