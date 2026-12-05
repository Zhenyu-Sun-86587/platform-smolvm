import { t } from "../../i18n"
import { useEffect, useState } from "react"
import { PlatformError } from "../../../../sdk/typescript/src/index"
import type { Machine, Operation } from "../../../../sdk/typescript/src/index"
import type { BucketStorageStatus } from "../../../../sdk/typescript/src/machine-storage"
import { api, segment } from "../../api"
import { CopyValue, Details, label, time } from "../../common"

const managedCapturesKey = "sandbox.managed-snapshot-operations"

export function operationHref(id: string) {
  return "#/operations/" + segment(id)
}

const actionNames: Record<string, [string, string]> = {
  create: ["Create machine", "创建机器"], delete: ["Delete machine", "删除机器"],
  start: ["Start machine", "启动机器"], stop: ["Stop machine", "停止机器"],
  reboot: ["Reboot machine", "重启机器"], vm_snapshot_delete: ["Delete snapshot or checkpoint", "删除快照或检查点"],
  pause: ["Pause machine", "暂停机器"], resume: ["Resume machine", "继续运行"],
  standby: ["Enter standby", "进入待机"], wake: ["Wake machine", "唤醒机器"],
  hibernate: ["Hibernate machine", "休眠机器"], idle_pause: ["Pause idle machine", "暂停空闲机器"],
  configure: ["Update configuration", "更新配置"], restore: ["Restore machine", "恢复机器"],
  independent_fork: ["Fork machine", "派生机器"], fork_batch: ["Fork machines", "批量派生机器"],
  vm_snapshot: ["Create checkpoint", "创建检查点"], vm_restore: ["Restore checkpoint", "恢复检查点"],
  vm_rollback: ["Roll back checkpoint", "回滚检查点"], machine_migrate: ["Migrate machine", "迁移机器"],
  snapshot_archive: ["Archive snapshot", "归档快照"], snapshot_unarchive: ["Retrieve snapshot", "取回快照"],
  snapshot_import: ["Import snapshot", "导入快照"], sync_keys: ["Sync SSH keys", "同步 SSH 密钥"],
  service_create: ["Create service", "创建服务"], task_start: ["Start task", "启动任务"],
  task_cancel: ["Cancel task", "取消任务"], machine_disk_backup: ["Back up disk", "备份磁盘"],
}

export function operationAction(kind: string) {
  return actionNames[kind] ? t(...actionNames[kind]) : label(kind)
}

export function operationTarget(machines: Machine[] | undefined, id?: string) {
  if (!id) return "—"
  return machines?.find(machine => machine.machine_id === id)?.name ?? (machines ? t("Deleted machine", "已删除机器") : t("Machine", "机器"))
}

export function operationOutcome(item: Operation) {
  if (item.effect === "partial") return t("Partially complete", "部分完成")
  if (item.effect === "unknown" || item.state === "recovery_required") return t("Outcome unknown", "结果待确认")
  switch (item.state) {
    case "queued": return t("Accepted", "已受理")
    case "dispatching":
    case "observing": return t("In progress", "进行中")
    case "succeeded": return t("Complete", "已完成")
    case "failed": return t("Failed", "失败")
    case "cancelled": return t("Cancelled", "已取消")
    default: return t("Outcome unknown", "结果待确认")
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
    <p>{t("Automation policy · Restore jobs paused", "自动化策略 · 恢复后暂停任务")}</p>
    {typeof captured === "number" && <p>{t("Saved Automation jobs ·", "已保存的自动化任务 ·")} {captured}</p>}
    {typeof paused === "number" && <p>{t("Paused Automation jobs ·", "已暂停的自动化任务 ·")} {paused}</p>}
    {restore && typeof paused === "number" && paused > 0 && item.machine_id &&
      <p><a href={"#/machines/" + segment(item.machine_id) + "/automations"}>{t("View restored Automation jobs", "查看已恢复的自动化任务")}</a></p>}
    {item.stage === "automation_snapshot_cancelling" && <p role="status">{t("Cancellation requested. The capture Operation is still settling.", "已请求取消，正在等待快照操作结束。")}</p>}
  </div>
}

export function BucketResult({ status }: { status: Omit<BucketStorageStatus, "bucket_supported"> }) {
  const durability = {
    local: t("Local file", "本地文件"),
    local_fsync: t("Local fsync", "本地同步写入"),
    remote_committed: t("Remote committed", "已提交到远端"),
    unknown: undefined,
  }[status.durability] ?? status.durability
  return <>
    <Details value={{
      backend: status.backend === "bucket" ? t("Bucket Storage", "对象存储") : t("Local file", "本地文件"),
      background_status: label(status.status),
      durability,
      unsynced_changes: status.status === "unavailable" && status.unsynced ? t("Unverified (treated as unsynced)", "尚未确认（按未同步处理）") : status.unsynced ? t("Yes", "是") : t("No", "否"),
      last_remote_commit: time(status.last_remote_commit),
    }} />
    {status.remote_ref && <details className="disclosure">
      <summary>{t("Last verified remote reference", "最近验证的远端引用")}</summary>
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
    <p>{writers.length} {t("restored disk writers", "个磁盘写入端已恢复")}</p>
    <details className="disclosure"><summary>{t("Technical details", "技术详情")}</summary><div className="rows">{writers.map(writer => <div className="row" key={writer.device_id}>
      <strong>{label(writer.role)}</strong><CopyValue value={writer.device_id} caption={t("Copy device ID", "复制设备标识")} />
      <CopyValue value={writer.generation_id} caption={t("Copy generation", "复制磁盘代次")} />
      {writer.writable_head_id && <CopyValue value={writer.writable_head_id} caption={t("Copy writable head", "复制写入端标识")} />}
    </div>)}</div></details>
  </>
}
