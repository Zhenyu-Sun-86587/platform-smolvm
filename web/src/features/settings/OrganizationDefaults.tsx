import { useState } from "react"
import type { FormEvent } from "react"
import { segment, useCollection } from "../../api"
import { Callout, Section, useRemote } from "../../common"
import { t } from "../../i18n"
import type { Actions } from "../../main"
import { Button } from "../../ui"
import styles from "./settings.module.css"
import catalog from "../catalog/catalog.module.css"

type Backup = { interval_seconds?: number; cron?: string; retention_seconds: number }
type Defaults = {
  cpu_count: number | null
  memory_mib: number | null
  backup_schedule: Backup | null
  keep_snapshot_versions: number | null
  idle_ignore_outbound: boolean | null
  bot_protection: "off" | "sleep_only" | "on" | null
}
type Quota = {
  used: number
  limit: number
  request?: { id: string; requested_limit: number; approved?: boolean }
}
type Props = { organization: string; role: string; revision: number; actions: Actions }
const root = (organization: string) => "organizations/" + segment(organization)
const numberOrNull = (value: FormDataEntryValue | null) => value ? Number(value) : null

export function OrganizationDefaults({ organization, role, revision, actions }: Props) {
  const path = root(organization)
  const defaults = useRemote<Defaults>(path + "/defaults", revision)
  const quota = useRemote<Quota>(path + "/machine-quota", revision)
  const editable = role === "owner" || role === "admin"
  const [status, setStatus] = useState<{ message?: string; error?: unknown }>({})
  const [busy, setBusy] = useState(false)

  async function run(task: () => Promise<unknown>) {
    setBusy(true)
    setStatus({})
    try {
      await task()
      actions.refresh()
      setStatus({ message: t("Saved", "已保存") })
    } catch (error) {
      setStatus({ error })
    } finally {
      setBusy(false)
    }
  }

  function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const values = new FormData(event.currentTarget)
    const interval = numberOrNull(values.get("interval_seconds"))
    const cron = String(values.get("cron") ?? "").trim()
    const retention = numberOrNull(values.get("retention_seconds"))
    const outbound = values.get("idle_ignore_outbound")
    const current = defaults.data
    if (!current) return
    if ((interval && cron) || Boolean(interval || cron) !== Boolean(retention)) {
      setStatus({ message: t("Enter either an interval or a cron expression, and a retention period.", "请填写一个备份间隔或 Cron 表达式，并填写保留时间。") })
      return
    }
    const next: Defaults = {
      cpu_count: numberOrNull(values.get("cpu_count")), memory_mib: numberOrNull(values.get("memory_mib")),
      backup_schedule: retention && (interval || cron) ? {
        ...(interval ? { interval_seconds: interval } : { cron }), retention_seconds: retention,
      } : null,
      keep_snapshot_versions: numberOrNull(values.get("keep_snapshot_versions")),
      idle_ignore_outbound: outbound === "" ? null : outbound === "ignore",
      bot_protection: (values.get("bot_protection") || null) as Defaults["bot_protection"],
    }
    const patch = Object.fromEntries(Object.entries(next).filter(([key, value]) => JSON.stringify(value) !== JSON.stringify(current[key as keyof Defaults])))
    if (!Object.keys(patch).length) return
    if ("bot_protection" in patch) patch.new_machines_only = values.get("new_machines_only") === "on"
    const saveDefaults = () => actions.mutate(path + "/defaults", patch, { method: "PATCH" })
    if ((next.keep_snapshot_versions ?? 1) < (current.keep_snapshot_versions ?? 1)) {
      actions.dialog({
        title: t("Reduce snapshot history", "减少快照历史版本"),
        description: t("Older versions outside the new limit will be deleted.", "超出新保留数的旧版本将被删除。"),
        submit: t("Reduce history", "减少保留版本"),
        destructive: true,
        act: saveDefaults,
      })
      return
    }
    void run(saveDefaults)
  }

  function requestQuota(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const values = new FormData(event.currentTarget)
    void run(() => actions.mutate(path + "/machine-quota/requests", {
      requested_limit: Number(values.get("requested_limit")), reason: String(values.get("reason") ?? ""),
    }))
  }

  const data = defaults.data
  const usage = quota.data
  const request = usage?.request
  return <div className={styles.organizationDefaults}>
    <Callout error={defaults.error ?? quota.error ?? status.error} />
    {status.message && <p role="status">{status.message}</p>}
    {data && <Section title={t("Machine defaults", "机器默认设置")}>
      <form className={catalog.form} key={organization + JSON.stringify(data)} onSubmit={save}>
        <fieldset className={styles.organizationFields} disabled={!editable || busy}>
          <legend>{t("Resources and policies", "规格与策略")}</legend>
          <div className={styles.organizationGrid}>
          <label>vCPU<input name="cpu_count" type="number" min={1} max={255} defaultValue={data.cpu_count ?? ""} placeholder={t("Installation default", "安装默认值")} /></label>
          <label>{t("Memory (MiB)", "内存（MiB）")}<input name="memory_mib" type="number" min={1} max={4294967295} defaultValue={data.memory_mib ?? ""} placeholder={t("Installation default", "安装默认值")} /></label>
          <label>{t("Snapshot versions to keep", "保留快照版本数")}<input name="keep_snapshot_versions" type="number" min={1} max={10} defaultValue={data.keep_snapshot_versions ?? ""} placeholder="1" /></label>
          <label>{t("Outbound connections and standby", "出站连接与待机")}
            <select name="idle_ignore_outbound" defaultValue={data.idle_ignore_outbound == null ? "" : data.idle_ignore_outbound ? "ignore" : "protect"}>
              <option value="">{t("Installation default", "安装默认值")}</option>
              <option value="protect">{t("Keep the machine active", "保持机器活跃")}</option>
              <option value="ignore">{t("Allow standby", "允许进入待机")}</option>
            </select>
          </label>
          <label>{t("Default HTTPS browser check", "默认 HTTPS 浏览器检查")}
            <select name="bot_protection" defaultValue={data.bot_protection ?? ""}>
              <option value="">{t("Installation default", "安装默认值")}</option>
              <option value="on">{t("On", "始终检查")}</option>
              <option value="sleep_only">{t("Sleep only", "只在休眠时检查")}</option>
              <option value="off">{t("Off", "关闭")}</option>
            </select>
          </label>
          </div>
          <label className={styles.organizationCheckbox}><input type="checkbox" name="new_machines_only" /> {t("Apply browser check changes to new machines only", "只对新机器应用浏览器检查改动")}</label>
        </fieldset>
        <fieldset className={styles.organizationFields} disabled={!editable || busy}>
          <legend>{t("Backup schedule", "备份计划")}</legend>
          <div className={styles.organizationGrid}>
          <label>{t("Backup interval (seconds)", "备份间隔（秒）")}<input name="interval_seconds" type="number" min={1} defaultValue={data.backup_schedule?.interval_seconds ?? ""} /></label>
          <label>{t("Backup cron (UTC)", "备份 Cron（UTC）")}<input name="cron" defaultValue={data.backup_schedule?.cron ?? ""} placeholder="0 3 * * *" /></label>
          <label>{t("Backup retention (seconds)", "备份保留时间（秒）")}<input name="retention_seconds" type="number" min={1} defaultValue={data.backup_schedule?.retention_seconds ?? ""} /></label>
          </div>
        </fieldset>
        {editable && <div className={styles.organizationActions}><Button variant="primary" type="submit" disabled={busy}>{t("Save defaults", "保存默认设置")}</Button></div>}
      </form>
    </Section>}
    {usage && <Section title={t("Machine quota", "机器配额")}>
      <div className={styles.organizationQuota}>
        <strong>{t(`${usage.used} of ${usage.limit} machines used`, `已用 ${usage.used} / ${usage.limit} 台`)}</strong>
        <progress value={usage.used} max={usage.limit} aria-label={t("Machine quota usage", "已用机器配额")} />
      </div>
      {request && <p>{t(`Requested limit ${request.requested_limit}`, `申请上限 ${request.requested_limit} 台`)} · {request.approved == null
        ? t("Pending", "待审批") : request.approved ? t("Approved", "已批准") : t("Declined", "已拒绝")}</p>}
      {role === "owner" && (!request || request.approved != null) && usage.limit < 1000 &&
        <form className={catalog.form + " " + styles.organizationForm} onSubmit={requestQuota}>
          <label>{t("Requested limit", "申请上限")}<input name="requested_limit" required type="number" min={usage.limit + 1} max={1000} /></label>
          <label>{t("Reason", "原因")}<textarea name="reason" maxLength={2000} /></label>
          <div className={styles.organizationActions}><Button type="submit" disabled={busy}>{t("Request a higher quota", "申请扩额")}</Button></div>
        </form>}
    </Section>}
  </div>
}

type SnapshotChoice = { shared: boolean; state: string; snapshot_version?: { name: string; current: boolean } }
export function TeamDefaultSnapshot({ organization, team, editable, revision, actions }: {
  organization: string; team: string; editable: boolean; revision: number; actions: Actions
}) {
  const path = root(organization) + "/teams/" + segment(team) + "/default-snapshot"
  const current = useRemote<{ snapshot_name: string }>(path, revision)
  const candidates = useCollection<SnapshotChoice>(editable ? "snapshots" : "", revision)
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const selected = current.data?.snapshot_name
  const options = [...new Set((candidates.items ?? []).flatMap(item =>
    item.shared && item.state === "ready" && item.snapshot_version?.current ? [item.snapshot_version.name] : []))]
  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    setBusy(true)
    setError(undefined)
    try {
      await actions.mutate(path, { snapshot_name: new FormData(event.currentTarget).get("snapshot_name") }, { method: "PUT" })
      actions.refresh()
    } catch (err) {
      setError(err)
    } finally {
      setBusy(false)
    }
  }
  return <Section title={t("Default snapshot", "默认快照")}>
    <Callout error={current.error ?? candidates.error ?? error} />
    {editable && selected !== undefined ? <form key={selected} className={catalog.form + " " + styles.organizationForm} onSubmit={save}>
      <label>{t("Shared snapshot", "共享快照")}<select name="snapshot_name" defaultValue={selected}>
        <option value="">{t("None", "无")}</option>
        {selected && !options.includes(selected) && <option value={selected}>{selected}</option>}
        {options.map(name => <option key={name}>{name}</option>)}
      </select></label>
      <div className={styles.organizationActions}><Button type="submit" disabled={busy}>{t("Save default snapshot", "保存默认快照")}</Button></div>
    </form> : selected !== undefined && <p>{selected || t("None", "无")}</p>}
  </Section>
}
