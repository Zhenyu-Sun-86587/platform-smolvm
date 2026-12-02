import { t } from "../../i18n"
import { useEffect, useRef, useState } from "react"
import type { DragEvent } from "react"
import { PlatformError } from "../../../../sdk/typescript/src/errors"
import type { FileTransfer } from "../../../../sdk/typescript/src/files"
import type { DesktopSession } from "../../../../sdk/typescript/src/index"
import { api } from "../../api"
import { Callout } from "../../common"
import { Button } from "../../ui"
import { captureDrop, entryPath, pathLabel, uploadDrop } from "../files/drop"
import { computer } from "./desktop-connection"
import styles from "./console.module.css"

interface DropItem {
  label: string
  id?: string
  state: "queued" | "not_run" | FileTransfer["state"]
  receipt?: FileTransfer
}

interface ActiveDrop {
  control: AbortController
  id?: string
  cancel?: Promise<FileTransfer | undefined>
}

const statusText = {
  queued: "Queued", not_run: "Not started", running: "Uploading", completed: "Completed",
  failed: "Failed", cancelled: "Cancelled", outcome_unknown: "Outcome unknown",
}

async function transferReceipt(machine: string, id: string, cancelling = false) {
  const signal = AbortSignal.timeout(4500)
  let receipt: FileTransfer | undefined
  for (let attempt = 0; attempt < 7 && !signal.aborted; attempt++) {
    try {
      receipt = cancelling ? await api.fs.cancel(machine, id, signal) : await api.fs.transfer(machine, id, signal)
      if (receipt.id !== id) return
      if (receipt.state !== "running") return receipt
      cancelling = !receipt.cancel_requested && cancelling
    } catch (error) {
      if (!(error instanceof PlatformError) || error.status !== 404) return receipt
    }
    await new Promise(resolve => setTimeout(resolve, 290))
  }
  return receipt
}

export function useDesktopDrop(machine: string, session?: DesktopSession) {
  const active = useRef<ActiveDrop | undefined>(undefined)
  const [working, setWorking] = useState(false)
  const [destination, setDestination] = useState("")
  const [items, setItems] = useState<DropItem[]>([])
  const [error, setError] = useState<unknown>()

  useEffect(() => () => {
    const work = active.current
    if (work?.id && !work.cancel) void transferReceipt(machine, work.id, true)
    work?.control.abort()
  }, [machine])

  function cancel() {
    const work = active.current
    if (!work || work.control.signal.aborted) return
    if (work.id) work.cancel = transferReceipt(machine, work.id, true)
    work.control.abort()
  }

  async function reconcile(id: string) {
    const receipt = await transferReceipt(machine, id)
    if (receipt && receipt.state !== "running") {
      setItems(previous => previous.map(item => item.id === id ? { ...item, state: receipt.state, receipt } : item))
      setError(undefined)
    } else {
      setError(new Error(t("A final receipt is unavailable for this transfer.")))
    }
  }

  async function run(capture: ReturnType<typeof captureDrop>, viewer: DesktopSession) {
    const work: ActiveDrop = { control: new AbortController() }
    const signal = work.control.signal
    const results: DropItem[] = []
    active.current = work
    setWorking(true)
    setDestination("")
    setItems([])
    setError(undefined)
    try {
      const [capabilities, latest] = await Promise.all([api.fs.capabilities(machine, signal), api.getMachine(machine, signal)])
      if (capabilities.version !== 2 || !capabilities.desktop_owner) {
        throw new Error(t("This Guest does not advertise desktop file drop."))
      }
      function checkExecution(current: typeof latest) {
        if (current.binding_generation !== viewer.binding_generation || current.binding?.execution_epoch !== viewer.execution_epoch ||
            current.binding.binding_id !== viewer.binding_id) {
          throw new Error(t("The desktop execution changed. Reconnect before dropping files."))
        }
      }
      checkExecution(latest)
      const nodes = await capture(signal, capabilities.max_archive_entries)
      if (!nodes.length) return
      const location = await computer.dropTarget(machine, signal)
      const directory = location.directory || location.directory_bytes
        ? entryPath({ path: location.directory ?? "", path_bytes: location.directory_bytes }) : undefined
      const home = location.home || (capabilities.home || capabilities.home_bytes
        ? entryPath({ path: capabilities.home ?? "", path_bytes: capabilities.home_bytes }) : undefined)
      const target = directory === undefined ? home : directory
      if (target === undefined) throw new Error(t("The Guest file manager directory and home are unavailable."))
      setDestination(directory === undefined ? t(`Guest home (${pathLabel(target)})`, `客户机主目录（${pathLabel(target)}）`) : pathLabel(directory))
      results.push(...nodes.map(node => ({ label: node.name, state: "queued" as const })))
      setItems([...results])
      for (const [index, node] of nodes.entries()) {
        if (signal.aborted) break
        work.id = undefined
        work.cancel = undefined
        let failure: unknown
        let receipt: FileTransfer | undefined
        try {
          if (!capabilities.operations.includes(node.file ? "write" : "archive")) {
            throw new Error(t("The Guest lacks the upload capability for this dropped item."))
          }
          const current = index ? await api.getMachine(machine, signal) : latest
          checkExecution(current)
          const intent = await api.intent(signal)
          results[index] = { label: node.name, state: "running" }
          setItems([...results])
          receipt = await uploadDrop(api.fs, machine, { directory, home }, node, {
            intent, signal, revision: current.revision, overwrite: "reject", maxBytes: capabilities.max_upload_bytes,
            desktopSession: viewer.desktop_session_id,
            maxEntries: capabilities.max_archive_entries,
            dispatched: () => {
              work.id = intent.key
              results[index] = { ...results[index], id: intent.key }
              setItems([...results])
            },
          })
          if (receipt.id !== intent.key) {
            receipt = undefined
            throw new Error(t("The server returned a different transfer receipt."))
          }
        } catch (problem) {
          failure = problem
          if (work.id && (signal.aborted || !(problem instanceof PlatformError) || problem.effect === "unknown")) {
            receipt = await work.cancel ?? await transferReceipt(machine, work.id)
          }
        }
        const mismatch = failure instanceof Error && failure.message.startsWith("The upload receipt did not match")
        const state = mismatch || receipt?.state === "running" ? "outcome_unknown"
          : receipt?.state ?? (work.id && (signal.aborted || !(failure instanceof PlatformError) || failure.effect === "unknown")
            ? "outcome_unknown" : signal.aborted ? "cancelled" : "failed")
        results[index] = { ...results[index], state, receipt: mismatch ? undefined : receipt }
        setItems([...results])
        if (state !== "completed") {
          if (failure && !signal.aborted) setError(failure)
          break
        }
      }
    } catch (problem) {
      if (!signal.aborted) setError(problem)
    } finally {
      if (active.current === work) {
        active.current = undefined
        setWorking(false)
        setItems(results.map(item => item.state === "queued" ? { ...item, state: "not_run" } : item))
      }
    }
  }

  function dragOver(event: DragEvent) {
    if (!session || !event.dataTransfer.types.includes("Files")) return
    event.preventDefault()
    event.dataTransfer.dropEffect = working ? "none" : "copy"
  }

  function drop(event: DragEvent) {
    if (!session || !event.dataTransfer.types.includes("Files")) return
    event.preventDefault()
    if (!active.current) void run(captureDrop(event.dataTransfer), session)
  }

  const panel = (working || items.length > 0 || error != null) && <section className={styles.dropPanel} aria-label={t("Desktop file transfers")}>
    <div className={styles.dropTitle}>
      <strong>{destination ? t(`Upload to ${destination}`, `上传至 ${destination}`) : t("Desktop file transfers")}</strong>
      {working ? <Button size="sm" onClick={cancel}>{t("Cancel upload")}</Button>
        : <Button size="sm" onClick={() => { setItems([]); setError(undefined) }}>{t("Dismiss")}</Button>}
    </div>
    {working && !items.length && <p role="status">{t("Preparing upload…")}</p>}
    <Callout error={error}/>
    {items.length > 0 && <ul>{items.map((item, index) => <li key={item.id ?? index}>
      <span>{item.label} · {t(statusText[item.state])}</span>
      {item.receipt?.message && item.state !== "completed" && <small>{item.receipt.message}</small>}
      {item.id && <small>{t("Receipt")} {item.id}</small>}
      {item.id && item.state === "outcome_unknown" && !working &&
        <Button size="sm" onClick={() => void reconcile(item.id!)}>{t("Check receipt")}</Button>}
    </li>)}</ul>}
  </section>
  return { dragOver, drop, panel }
}
