import { friendlyText } from "../../display"
import { t } from "../../i18n"
import { useState } from "react"
import type { Machine, Operation, Page } from "../../../../sdk/typescript/src/index"
import { machine as machinePath, terminalStates } from "../../../../sdk/typescript/src/index"
import type { BucketStorageStatus, MachineBackup, MachineBackupSchedule } from "../../../../sdk/typescript/src/machine-storage"
import type { Actions } from "../../main"
import { bundleBound, Callout, CopyValue, label, machinePowerState, Section, State, str, time, useRemote } from "../../common"
import { Button } from "../../daytona/button"
import { BucketResult, operationHref, operationOutcome, useOperation } from "../operations/OperationResults"

type Props = { machine: Machine; revision: number; actions: Actions }

export function MachineBackups({ machine, revision, actions }: Props) {
  const root = machinePath(machine.machine_id) + "/backups"
  const [cursor, setCursor] = useState("")
  const [restoreAttempt, setRestoreAttempt] = useState<{ operationId: string }>()
  const requestPath = cursor ? root + "?" + new URLSearchParams({ cursor }) : root
  const schedule = useRemote<MachineBackupSchedule>(root + "/schedule", revision)
  const page = useRemote<Page<MachineBackup>>(requestPath, revision)
  const pendingRestore = useOperation(restoreAttempt?.operationId, revision)
  const restoreBusy = Boolean(restoreAttempt && (!pendingRestore?.item || !terminalStates.has(pendingRestore.item.state) ||
    pendingRestore.item.state === "recovery_required"))
  const diskCapability = machine.capabilities?.machine_disk_backup
  const diskBlock = !bundleBound(machine) || machine.boot_mode !== "system" ? t("Disk backups require a managed System machine.")
    : diskCapability?.status === "unsupported" ? t(diskCapability.message || diskCapability.reason_code || "Disk backups are unavailable on this Worker.")
    : undefined
  const power = machinePowerState(machine)
  const statepointBlock = !bundleBound(machine) || machine.boot_mode !== "system"
    ? t("Full backups require a managed System machine.", "完整备份需要托管系统虚拟机。")
    : (power !== "running" && power !== "standby"
      ? t("Start this machine before capturing or restoring a full backup.", "请先启动机器，再创建或恢复完整备份。")
      : undefined)
  const diskCaptureBlock = diskBlock || (power !== "running" && power !== "stopped" ? t("Start or stop this machine before capturing its disks.", "请将机器启动或停止后再备份磁盘。") : undefined)
  const diskRestoreBlock = diskBlock || (power !== "stopped" ? t("Stop this machine before restoring its disk backup.", "请先停止机器，再恢复磁盘备份。") : undefined)
  const busy = Boolean(machine.operation_id) || restoreBusy

  function newSchedule() {
    actions.dialog({
      title: t("Set backup schedule"),
      fields: [
        { name: "interval", type: "number", label: t("Interval in seconds"), min: 1, value: schedule.data?.interval_seconds },
        { name: "cron", label: t("Five-field cron (UTC)"), value: schedule.data?.cron },
        { name: "retention", type: "number", label: t("Retention in seconds"), min: 1, required: true,
          value: schedule.data?.retention_seconds || 86400 },
      ],
      act: async values => {
        const interval = str(values, "interval")
        const cron = str(values, "cron").trim()
        if (Boolean(interval) === Boolean(cron)) throw new Error(t("Enter one interval or cron expression."))
        return actions.mutate(root + "/schedule", {
          ...(interval ? { interval_seconds: Number(interval) } : { cron }),
          retention_seconds: Number(str(values, "retention")),
        }, { method: "PUT" })
      },
    })
  }

  function capture(kind: MachineBackup["kind"]) {
    const disk = kind === "disk"
    actions.dialog({
      title: disk ? t("Capture disk backup") : t("Capture full backup", "创建完整备份"),
      description: disk ? (power === "running"
        ? t("Save the running machine’s system and managed disks to offsite storage.", "将运行机的系统盘和托管数据盘备份到独立存储。")
        : t("Save the stopped machine’s system disk and its attached managed disks.")) : t("Save this machine’s disks and RAM."),
      submit: t("Capture"),
      act: () => actions.mutate(root, { kind, expected_generation: machine.binding_generation }, { revision: machine.revision }),
    })
  }

  function restore(backup: MachineBackup) {
    const disk = backup.kind === "disk"
    actions.dialog({
      title: disk ? t("Restore disk backup on the original machine") : t("Restore backup on this machine"),
      description: disk ? t("Replace the stopped machine’s disk writers with the chosen backup, then cold-start it.") :
        t("Replace the current machine state with its saved disks and RAM. Conflicting writable disks may be replaced with restored copies."),
      content: <p><strong>{machine.name}</strong> · {time(backup.created_at)}</p>,
      submit: t("Restore"), destructive: true,
      act: async () => {
        const item = await actions.mutate(root + "/" + encodeURIComponent(backup.backup_id) + "/restore", {
          expected_generation: machine.binding_generation, confirm: true,
        }, { revision: machine.revision })
        setRestoreAttempt({ operationId: item.operation_id })
        return item
      },
    })
  }

  return <>
    <Section title={t("Backup schedule")}>
      <Callout error={schedule.error} />
      {!schedule.data && !schedule.error && <p role="status">{t("Loading backup schedule…")}</p>}
      {schedule.data && <>
        <p>{schedule.data.enabled ? (schedule.data.cron ? t("Cron ") + schedule.data.cron + " UTC" :
          t("Every ") + schedule.data.interval_seconds + t(" seconds")) : t("Off")}</p>
        {schedule.data.enabled && <p>{t("Next run")} {time(schedule.data.next_at)} {t("· Retain for")} {schedule.data.retention_seconds} {t("seconds")}</p>}
        <Button type="button" onClick={newSchedule}>{t("Set schedule")}</Button>
        {schedule.data.enabled && <Button type="button" variant="outline" onClick={() => actions.dialog({
          title: t("Clear backup schedule"), submit: t("Clear"),
          act: () => actions.mutate(root + "/schedule", {}, { method: "DELETE" }),
        })}>{t("Clear schedule")}</Button>}
      </>}
    </Section>
    <Section title={t("Machine backups")} actions={<>
      <Button type="button" disabled={busy || Boolean(statepointBlock)} title={statepointBlock} onClick={() => capture("statepoint")}>{t("Capture backup", "立即备份")}</Button>
      <Button type="button" variant="outline" disabled={busy || Boolean(diskCaptureBlock)} onClick={() => capture("disk")}>{t("Capture disk backup")}</Button>
    </>}>
      {statepointBlock && <p role="status">{friendlyText(statepointBlock)}</p>}
      {diskCaptureBlock && <p role="status">{friendlyText(diskCaptureBlock)}</p>}
      {busy && <p role="status">{t("Follow the active operation before changing machine backups.")}</p>}
      {restoreAttempt && <p><a href={operationHref(restoreAttempt.operationId)}>{t("View restore operation")}</a>
        {pendingRestore?.error && restoreBusy ? t(" · Outcome unknown") : pendingRestore?.item && <> · {operationOutcome(pendingRestore.item)}</>}</p>}
      <Callout error={pendingRestore?.error} />
      <Callout error={page.error} />
      {!page.data && !page.error && <p role="status">{t("Loading machine backups…")}</p>}
      {page.data?.items.length === 0 && <p>{t("No backups yet.")}</p>}
      {page.data && page.data.items.length > 0 && <table aria-label={t("Machine backup history")}>
        <thead><tr><th scope="col">{t("Created")}</th><th scope="col">{t("Backup")}</th><th scope="col">{t("State")}</th><th scope="col">{t("Actions")}</th></tr></thead>
        <tbody>{page.data.items.map(item => <tr key={item.backup_id}>
          <td>{time(item.created_at)}</td>
          <th scope="row">
            <p>{item.includes_ram ? t("Full StatePoint · RAM and disks") : "Disks"}{item.disks?.length ? " · " + item.disks.length + t(" disks") : ""}</p>
            {!!item.disks?.length && <details><summary>{t("Disk generations")}</summary>
              <ul>{item.disks.map(disk => <li key={disk.device_id}>{label(disk.role)} · <CopyValue value={disk.device_id} caption={t("Copy device ID", "复制设备标识")} /> · <CopyValue value={disk.generation_id} caption={t("Copy generation", "复制磁盘代次")} /></li>)}</ul>
            </details>}
          </th>
          <td><State value={item.state} />{item.failure?.message && <p>{friendlyText(item.failure.message)}</p>}</td>
          <td><a href={operationHref(item.operation_id)}>{t("Capture operation")}</a>
            {item.delete_operation_id && <p><a href={operationHref(item.delete_operation_id)}>{t("Delete operation")}</a></p>}
            {item.state === "ready" && <div className="actions">
              <Button type="button" variant="outline" disabled={item.machine_id !== machine.machine_id || busy ||
                (item.kind === "disk" ? Boolean(diskRestoreBlock) : Boolean(statepointBlock))} title={item.kind === "disk" ? diskRestoreBlock : statepointBlock} onClick={() => restore(item)}>{t("Restore")}</Button>
              <Button type="button" variant="outline" disabled={busy} onClick={() => actions.dialog({
                title: t("Delete backup"), submit: t("Delete"), destructive: true,
                content: <p>{machine.name} · {time(item.created_at)}</p>,
                act: () => actions.mutate(root + "/" + encodeURIComponent(item.backup_id), {},
                  { method: "DELETE", revision: item.revision }),
              })}>{t("Delete")}</Button>
            </div>}
          </td>
        </tr>)}</tbody>
      </table>}
      {cursor && <Button type="button" variant="outline" onClick={() => setCursor("")}>{t("First page")}</Button>}
      {page.data?.next_cursor && <Button type="button" variant="outline" onClick={() => setCursor(page.data?.next_cursor ?? "")}>{t("Next page")}</Button>}
    </Section>
  </>
}

export function MachineStorage({ machine, revision, actions }: Props) {
  const path = machinePath(machine.machine_id) + "/storage"
  const storage = useRemote<BucketStorageStatus>(path, revision)
  const [submitted, setSubmitted] = useState<{ item: Operation; previousAttempt?: string }>()
  const current = storage.data
  const recent = submitted?.item.machine_id === machine.machine_id &&
    (!current?.attempt_id || current.attempt_id === submitted.previousAttempt) ? submitted.item : undefined
  const attempt = recent?.operation_id ?? current?.attempt_id
  const observed = useOperation(attempt, revision)
  const op = observed?.item ?? recent
  const operationPending = op && (!terminalStates.has(op.state) || op.state === "recovery_required")
  const knownAttempt = op?.kind === "bucket_storage" || current?.attempt_id === attempt && /^op_/.test(attempt ?? "")
  const inProgress = Boolean(machine.operation_id || operationPending || current?.status === "pending")
  const needsRecovery = op?.state === "recovery_required"
  const canChange = current?.bucket_supported && current.status !== "unavailable" &&
    machinePowerState(machine) === "running" && !inProgress && !observed?.error &&
    (!knownAttempt || Boolean(op))
  const newAttempt = current?.status === "failed" || op?.state === "failed" || op?.state === "cancelled"

  async function configure(body: { backend: "bucket" | "file" } | { sync: true }) {
    const item = await actions.mutate(path, { ...body, expected_generation: machine.binding_generation }, {
      method: "PUT", revision: machine.revision,
    })
    setSubmitted({ item, previousAttempt: current?.attempt_id })
    return item
  }

  const syncDescription = newAttempt ? t("Submit a new sync attempt for the current writable disks. The previous operation remains in history.") :
    t("Commit the current writable disks to Bucket Storage.")
  const changeDescription = newAttempt ? t("Submit a new attempt to change the backend. The previous operation remains in history.") : undefined

  return <Section title={t("Block storage")}>
    <Callout error={storage.error} />
    {current && <BucketResult status={current} />}
    {attempt && <p>{knownAttempt ? <a href={operationHref(attempt)}>{t("View operation", "查看操作")}</a> : t("Storage operation", "存储操作")}
      {observed?.error && (!op || operationPending) ? t(" · Outcome unknown") : op && <> · {operationOutcome(op)}</>}</p>}
    {knownAttempt && <Callout error={observed?.error} />}
    {op?.error?.message && <p role="alert">{op.error.code} · {friendlyText(op.error.message)}</p>}
    {needsRecovery && <p>{t("Reconcile the original operation to determine its result.")}</p>}
    {current ? <>
      {current.status === "unavailable" && <p>{t("Worker status is unavailable. The last verified remote reference is retained.")}</p>}
      {!current.bucket_supported ? <p>{t("Bucket Storage is unavailable on this Worker.")}</p> : <>
        {machinePowerState(machine) !== "running" && <p>{t("Start this machine to change online storage.")}</p>}
        {inProgress && !needsRecovery && <p role="status">{t("Follow the active operation before changing storage.")}</p>}
        <div className="actions">
          {current.backend === "bucket" && <Button type="button" variant="outline" disabled={!canChange} onClick={() => actions.dialog({
            title: t("Sync Bucket Storage"), description: syncDescription, submit: newAttempt ? t("Start new sync attempt") : t("Sync"),
            act: () => configure({ sync: true }),
          })}>{newAttempt ? t("Start new sync attempt") : t("Sync")}</Button>}
          <Button type="button" variant="outline" disabled={!canChange} onClick={() => actions.dialog({
            title: current.backend === "bucket" ? t("Change to local file storage") : t("Change to Bucket Storage"),
            description: changeDescription, submit: newAttempt ? t("Start new attempt") : t("Change storage"),
            act: () => configure({ backend: current.backend === "bucket" ? "file" : "bucket" }),
          })}>{newAttempt ? t("Start new backend attempt") : t("Change backend")}</Button>
        </div>
      </>}
    </> : !storage.error && <p role="status">{t("Loading storage status…")}</p>}
  </Section>
}
