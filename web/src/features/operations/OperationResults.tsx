import { useEffect, useState } from "react"
import { PlatformError } from "../../../../sdk/typescript/src/index"
import type { Operation } from "../../../../sdk/typescript/src/index"
import type { BucketStorageStatus } from "../../../../sdk/typescript/src/machine-storage"
import { api, segment } from "../../api"
import { Details, label, time } from "../../common"

const managedCapturesKey = "sandbox.managed-snapshot-operations"

export function operationHref(id: string) {
  return "#/operations/" + segment(id)
}

export function operationOutcome(item: Operation) {
  if (item.effect === "partial") return "Partially complete"
  if (item.effect === "unknown" || item.state === "recovery_required") return "Outcome unknown"
  switch (item.state) {
    case "queued": return "Accepted"
    case "dispatching":
    case "observing": return "In progress"
    case "succeeded": return "Complete"
    case "failed": return "Failed"
    case "cancelled": return "Cancelled"
    default: return "Outcome unknown"
  }
}

export function useOperation(id: string | undefined, revision: number) {
  const [current, setCurrent] = useState<{ id: string; item?: Operation; error?: unknown }>()
  useEffect(() => {
    if (!id) return
    const abort = new AbortController()
    let retry: number | undefined
    const read = () => {
      void api.waitOperation(id, {
        signal: abort.signal,
        onUpdate: item => {
          if (abort.signal.aborted) return
          if (item.kind === "vm_snapshot" && item.stage.startsWith("automation_snapshot_")) rememberManagedSnapshot(item)
          setCurrent(previous => previous?.id === id && previous.item?.revision === item.revision && !previous.error ?
            previous : { id, item })
        },
      }).catch(error => {
        if (abort.signal.aborted) return
        setCurrent(previous => ({ id, item: previous?.id === id ? previous.item : undefined, error }))
        if (!(error instanceof PlatformError) || error.status >= 500 || error.status === 408) {
          retry = window.setTimeout(read, 2500)
        }
      })
    }
    read()
    return () => {
      abort.abort()
      window.clearTimeout(retry)
    }
  }, [id, revision])
  return current?.id === id ? current : undefined
}

function rememberedManagedCaptures(): string[] {
  try {
    const saved: unknown = JSON.parse(sessionStorage.getItem(managedCapturesKey) ?? "[]")
    return Array.isArray(saved) ? saved.filter((id): id is string => typeof id === "string") : []
  } catch {
    return []
  }
}

export function rememberManagedSnapshot(item: Operation): Operation {
  try {
    const recent = rememberedManagedCaptures()
    if (!recent.includes(item.operation_id)) {
      sessionStorage.setItem(managedCapturesKey, JSON.stringify([item.operation_id, ...recent].slice(0, 40)))
    }
  } catch {}
  return item
}

export function isManagedSnapshotCapture(item: Operation) {
  return item.kind === "vm_snapshot" && (item.result?.managed_automations === true ||
    item.stage.startsWith("automation_snapshot_") || rememberedManagedCaptures().includes(item.operation_id))
}

export function SnapshotAutomationResult({ item }: { item: Operation }) {
  const captured = item.result?.captured_automations
  const paused = item.result?.paused_automations
  const restore = item.kind === "vm_restore"
  if (!(restore ? item.result?.managed_automations === true || typeof paused === "number" : isManagedSnapshotCapture(item))) return null
  return <div className="panel-body">
    <p>Automation policy · Restore jobs paused</p>
    {typeof captured === "number" && <p>Saved Automation jobs · {captured}</p>}
    {typeof paused === "number" && <p>Paused Automation jobs · {paused}</p>}
    {restore && typeof paused === "number" && paused > 0 && item.machine_id &&
      <p><a href={"#/machines/" + segment(item.machine_id) + "/automations"}>View restored Automation jobs</a></p>}
    {item.stage === "automation_snapshot_cancelling" && <p role="status">Cancellation requested. The capture Operation is still settling.</p>}
  </div>
}

export function BucketResult({ status }: { status: Omit<BucketStorageStatus, "bucket_supported"> }) {
  const durability = {
    local: "Local file",
    local_fsync: "Local fsync",
    remote_committed: "Remote committed",
    unknown: "Unknown",
  }[status.durability] ?? status.durability
  return <>
    <Details value={{
      backend: status.backend === "bucket" ? "Bucket Storage" : "Local file",
      background_status: label(status.status),
      durability,
      unsynced_changes: status.status === "unavailable" && status.unsynced ? "Unverified (treated as unsynced)" : status.unsynced ? "Yes" : "No",
      last_remote_commit: time(status.last_remote_commit),
    }} />
    {status.remote_ref && <details className="disclosure">
      <summary>Last verified remote reference</summary>
      <Details value={{
        closure_digest: status.remote_ref.closure_digest,
        bundle_digest: status.remote_ref.bundle_digest,
        reader_id: status.remote_ref.reader_id,
        disk_generations: status.remote_ref.disk_generations,
      }} />
    </details>}
  </>
}

export function BackupRestoreResult({ item }: { item: Operation }) {
  const writers = item.result?.disk_writers
  if (item.kind !== "machine_disk_backup" || !Array.isArray(writers)) return null
  return <>
    <p>{writers.length} restored disk writers</p>
    <div className="rows">{writers.map(writer => <div className="row" key={writer.device_id}>
      <strong>{writer.device_id}</strong><span>{writer.role}</span><code>{writer.generation_id}</code>
      {writer.writable_head_id && <code>{writer.writable_head_id}</code>}
    </div>)}</div>
  </>
}
