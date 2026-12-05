import { friendlyText, hasOpaqueID, runtimeLabel } from "./display"
import { machineHref } from "./routes"
import { WarmPoolProfiles } from "./features/settings/WarmPoolProfiles"
import { MemoryOptions } from "./features/settings/MemoryOptions"
import { ClientPairCode } from "./features/settings/ClientPairCode"
import { SettingsSwitch } from "./features/settings/SettingsSwitch"
import { Oversubscription } from "./features/settings/Oversubscription"
import { setAdvancedMode, useAdvancedMode } from "./advanced-mode"
import { Capabilities } from "./features/settings/Capabilities"
import { locale, t } from "./i18n"
import { Archive, Building2, FileClock, RefreshCw, Settings2, Stethoscope, Layers3, Server } from "lucide-react"
import { useEffect, useRef, useState } from "react"
import { Button, EmptyState, PageHeader } from "./ui"
import { ApiKeys } from "./features/settings/ApiKeys"
import { MigrationJournalDetails, useMigrationJournal } from "./features/machine/MachineMigration"
import { BackupRestoreResult, BucketResult, isManagedSnapshotCapture, operationAction, operationTarget, operationOutcome, SnapshotAutomationResult, useOperation } from "./features/operations/OperationResults"
import { SnapshotTransferStatus } from "./features/catalog/SnapshotTransferStatus"
import { PreviewPage } from "./features/settings/Previews"
import styles from "./features/settings/settings.module.css"
import catalog from "./features/catalog/catalog.module.css"
import { PlatformError, terminalStates } from "../../sdk/typescript/src/index"
import type { BucketStorageStatus } from "../../sdk/typescript/src/machine-storage"
import type { Control, BackupPolicy, BackupRun, LifecyclePolicy, Machine, NetworkDefaults, Operation, Page, PolicyApplication, PrivateNetwork, RuntimeProfile, SystemMetrics, WarmPoolStatus, Worker } from "../../sdk/typescript/src/index"
import { policyFields, policyInput } from "./lifecycle-policy"
import { operation } from "../../sdk/typescript/src/index"
import { api, Callout, CopyValue, Details, label, networkModes, num, Records, Section, segment, State, str, time, useRemote } from "./common"
import { fixtureScene, metricAvailability, metricNumber, useCollection } from "./api"
import type { Actions } from "./main"
import { memoryForkBackendLabel, memoryForkProfileLabel } from "./memory-fork"

export type SystemTab = "operations" | "settings" | "diagnostics" | "templates" | "backups" | "api-keys"
  | "agents" | "domains" | "environment"
type Props = { tab: SystemTab; machines?: Machine[]; id?: string; actions: Actions; revision: number; operationIds: string[]; create?: boolean;
  platformBackupAccess?: boolean; organizationBackupAccess?: boolean }

const systemPages = () => ({
  operations: { title: t("Operations", "操作"), Icon: FileClock, description: t("Inspect platform operations, results, and recovery.", "查看平台操作、执行结果和恢复进度。") },
  settings: { title: t("Settings", "设置"), Icon: Settings2, description: t("Manage credentials and defaults for this deployment.", "管理平台凭据和默认配置。") },
  diagnostics: { title: t("Diagnostics", "诊断"), Icon: Stethoscope, description: t("Inspect control status, runtime profiles, and observations.", "查看控制服务状态、运行时配置和采样指标。") },
  templates: { title: t("Templates", "模板"), Icon: Layers3, description: t("Manage the template versions available for new machines.", "管理新建机器所用的模板版本。") },
  backups: { title: t("Backups", "备份"), Icon: Archive, description: t("Back up a machine or set an automatic backup schedule.", "备份机器，或设置自动备份计划。") },
})
export function System({ tab, ...props }: Props) {
  if (tab === "api-keys") return <ApiKeys machines={props.machines} actions={props.actions} revision={props.revision} create={props.create} />
  if (tab === "agents" || tab === "domains" || tab === "environment") return <PreviewPage key={tab} page={tab} />
  const { title, Icon, description } = systemPages()[tab]
  return <>
    <PageHeader title={title} icon={tab === "settings" ? <Building2 /> : <Icon />} description={description}
      actions={<Button variant="secondary" onClick={props.actions.refresh}><RefreshCw size={14} /> {t("Refresh", "刷新")}</Button>} />
    {tab === "operations" ? <Operations {...props} /> : tab === "templates" ? <Templates {...props} />
      : tab === "diagnostics" ? <Diagnostics actions={props.actions} revision={props.revision} machines={props.machines} /> : tab === "backups" ? <Backups {...props} /> : <Settings {...props} />}
  </>
}

function oversubRatio(capacity: number, physical?: number) {
  if (!physical || physical <= 0 || capacity <= physical) return ""
  const ratio = (capacity / physical).toFixed(1)
  return t(` (${ratio}× oversub)`, `（超配 ${ratio} 倍）`)
}

function pressureTone(level?: string) {
  if (!level || level === "unknown") return "neutral"
  if (level === "normal" || level === "none" || level === "ok") return "good"
  if (level.includes("critical") || level.includes("evict")) return "bad"
  return "pending"
}

function WorkerCapacity({ worker }: { worker: Worker }) {
  const budget = worker.sample?.budget
  if (!worker.fresh_budget || !budget) return null
  const { allocated, capacity } = budget
  return <div className="worker-capacity">{[
    { name: "vCPU", used: allocated?.vcpus, total: capacity.vcpus, unit: "" },
    { name: t("Memory", "内存"), used: allocated && allocated.memory_mib / 1024, total: capacity.memory_mib / 1024, unit: " GiB" },
    { name: t("Storage", "存储"), used: allocated && allocated.storage_bytes / 2**30, total: capacity.storage_bytes / 2**30, unit: " GiB" },
  ].filter(item => item.total > 0).map(({name, used, total, unit}) =>
    <label key={name}><span>{name} · {used != null && used.toLocaleString(locale(), {maximumFractionDigits: 1}) + " / "}{total.toLocaleString(locale(), {maximumFractionDigits: 1})}{unit}</span>
      {used != null && <progress value={Math.min(used, total)} max={total} />}</label>)}</div>
}

function Workers({ actions, revision }: Pick<Props, "actions" | "revision">) {
  const [sample, setSample] = useState(0)
  useEffect(() => {
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") setSample(value => value + 1)
    }, 15000)
    return () => window.clearInterval(timer)
  }, [])
  const workers = useCollection<Worker>("workers", revision + sample)
  return <Section title={t("Workers & pressure", "工作节点与资源压力")}>
    <Callout error={workers.error} />
    {workers.items?.length === 0 && <EmptyState icon={<Server size={18} />} title={t("No workers connected", "暂无工作节点")}
        description={t("Connect a worker to see its capacity and resource pressure.", "连接工作节点后，即可查看容量与资源压力。")} />}
    <div className="rows">{workers.items?.map(worker => {
      const budget = worker.sample?.budget
      const phys = budget?.physical
      const bp = budget?.pressure
      const sp = worker.sample?.pressure
      const level = worker.fresh_budget ? bp?.level || (sp ? sp.memory_stalled || sp.disk_stalled ? "stalled" : "normal" : "unknown") : "unknown"
      const local = worker.worker_id === "local-worker"
      const status = worker.observed_status
      return <div key={worker.worker_id} className="service-row">
        <div className="row">
          <strong>{local ? t("Local worker", "本机节点") : worker.name && !hasOpaqueID(worker.name) ? worker.name : t("Worker", "工作节点")}</strong>
          {status && status !== "unknown" ? <State value={status === "ready" ? "healthy" : status} /> : <span className="muted">{t("Awaiting status", "等待状态上报")}</span>}
          {level && level !== "unknown" && <span className={`state ${pressureTone(level)}`} title={t("Host pressure level", "主机压力等级")}><i aria-hidden="true" />{t("Pressure", "资源压力")} · {label(level)}</span>}
          {worker.desired_mode !== "active" && <span>{label(worker.maintenance.phase)}</span>}
          {budget?.memory_oversubscribed && <span className="state info"><i aria-hidden="true" />{t("Memory oversubscribed", "内存超配")}</span>}
          {!local && <Button variant="secondary" onClick={() => actions.dialog({
            title: t("Worker maintenance", "工作节点维护"), submit: t("Apply", "应用"), fields: [
              {name: "mode", label: t("Desired mode", "目标模式"), value: worker.desired_mode, options: ["active", "cordoned", "draining"].map(value => ({value, label: label(value)}))},
              {name: "reason", label: t("Reason", "原因"), required: true},
            ], act: form => actions.mutate("workers/" + segment(worker.worker_id) + "/maintenance",
              {mode: str(form, "mode"), reason: str(form, "reason")}, {method:"PATCH", revision:worker.revision}),
          })}>{t("Change mode", "更改模式")}</Button>}
        </div>
        <WorkerCapacity worker={worker} />
        {budget && <details className="disclosure">
          <summary>{t("Capacity, oversubscription & host pressure", "容量、超配与主机压力")}</summary>
          <dl className="details">
            <div><dt>{t("vCPU (alloc / logical", "vCPU（已分配 / 逻辑容量")}{phys ? t(" / phys", " / 物理容量") : ""})</dt><dd>
              {budget.allocated && budget.allocated.vcpus + " / "}{budget.capacity.vcpus}{phys ? ` / ${phys.vcpus}${oversubRatio(budget.capacity.vcpus, phys.vcpus)}` : ""}
            </dd></div>
            <div><dt>{t("Memory (alloc / logical", "内存（已分配 / 逻辑容量")}{phys ? t(" / phys", " / 物理容量") : ""})</dt><dd>
              {budget.allocated && budget.allocated.memory_mib + " / "}{budget.capacity.memory_mib} MiB{phys ? ` / ${phys.memory_mib} MiB${oversubRatio(budget.capacity.memory_mib, phys.memory_mib)}` : ""}
            </dd></div>
            <div><dt>{t("Storage (alloc / logical", "存储（已分配 / 逻辑容量")}{phys ? t(" / phys", " / 物理容量") : ""})</dt><dd>
              {budget.allocated && (budget.allocated.storage_bytes / 2**30).toFixed(1) + " / "}{(budget.capacity.storage_bytes / 2**30).toFixed(1)} GiB
              {phys ? ` / ${(phys.storage_bytes / 2**30).toFixed(1)} GiB${oversubRatio(budget.capacity.storage_bytes, phys.storage_bytes)}` : ""}
            </dd></div>
            {sp && <div><dt>{t("Host MemAvailable", "主机可用内存")}</dt><dd>{sp.available_memory_mib.toLocaleString()} MiB{sp.memory_stalled ? t(" (stalled)", "（已停顿）") : ""}</dd></div>}
            {typeof bp?.headroom_bytes === "number" && <div><dt>{t("Memory headroom", "内存余量")}</dt><dd>{(bp.headroom_bytes / 2**20).toFixed(0)} MiB</dd></div>}
            {(typeof bp?.memory_psi_some_avg10 === "number" || typeof bp?.memory_psi_full_avg10 === "number") && (
              <div><dt>{t("Memory PSI (10s some / full)", "内存压力 PSI（10 秒，部分 / 完全停顿）")}</dt><dd>
                {(bp?.memory_psi_some_avg10 ?? 0).toFixed(2)}% / {(bp?.memory_psi_full_avg10 ?? 0).toFixed(2)}%
              </dd></div>
            )}
            {typeof bp?.cpu_psi_some_avg10 === "number" && <div><dt>{t("CPU PSI (10s some)", "CPU 压力 PSI（10 秒，部分停顿）")}</dt><dd>{bp.cpu_psi_some_avg10.toFixed(2)}%</dd></div>}
            {typeof budget.storage_available_bytes === "number" && (
              <div><dt>{t("Disk free / min floor", "可用磁盘空间 / 最低预留")}</dt><dd>
                {(budget.storage_available_bytes / 2**30).toFixed(1)} GiB
                {typeof budget.storage_min_free_bytes === "number" ? ` / ${(budget.storage_min_free_bytes / 2**30).toFixed(1)} GiB` : ""}
              </dd></div>
            )}
            <div><dt>{t("Sampled at", "采样时间")}</dt><dd>{time(worker.sampled_at)}</dd></div>
          </dl>
        </details>}
        {!!worker.maintenance.blockers?.length && <p>{t("Blockers", "阻塞原因")} · {worker.maintenance.blockers.map(value => friendlyText(label(value))).join(", ")}</p>}
      </div>
    })}</div>
  </Section>
}

function Backups({ actions, revision, machines, platformBackupAccess, organizationBackupAccess }: Omit<Props,"tab">) {
  const policies = useCollection<BackupPolicy>(platformBackupAccess ? "backups/policies" : "", revision)
  const runs = useCollection<BackupRun>(platformBackupAccess ? "backups" : "", revision)
  const [machineID, selectMachine] = useState("")
  const selected = machines?.find(machine => machine.machine_id === machineID) ?? machines?.[0]
  return <>
    <Section title={t("Machine backups", "机器备份")} actions={organizationBackupAccess && <a href="#/settings/defaults">
      {t("Set the organization backup schedule", "设置组织默认备份计划")}
    </a>}>
      {selected ? <form className={catalog.form + " " + styles.organizationForm} onSubmit={event => {
        event.preventDefault()
        location.hash = machineHref(selected.machine_id, "backups")
      }}>
        <label><span>{t("Machine", "机器")}</span><select aria-label={t("Machine", "机器")} value={selected.machine_id}
          onChange={event => selectMachine(event.target.value)}>
          {machines?.map(machine => <option key={machine.machine_id} value={machine.machine_id}>{machine.name}</option>)}
        </select></label>
        <div><Button type="submit" variant="primary">{t("Open machine backups", "打开机器备份")}</Button></div>
      </form> : machines && <EmptyState icon={<Server size={18} />} title={t("No machines to back up", "暂无可备份的机器")}
        action={<a href="#/machines">{t("Go to machines", "前往机器列表")}</a>} />}
    </Section>
    {platformBackupAccess && <>
    <Section title={t("Platform backup policies", "平台备份策略")}><Callout error={policies.error} />
      {!policies.items && !policies.error && <p role="status">{t("Loading backup policies…", "正在加载备份策略…")}</p>}
      {policies.items?.length === 0 && <EmptyState icon={<Archive size={18} />} title={t("No scheduled backups", "暂无备份计划")}
        description={t("The installation administrator configures platform backup destinations and schedules in the server settings.", "安装管理员可在服务器配置中设置平台备份位置和计划。机器备份可在上方直接打开。")} />}
      <div className="rows">{policies.items?.map(policy => <div className="row" key={policy.policy_id}>
        <strong>{hasOpaqueID(policy.policy_id) ? t("Backup policy", "备份策略") : policy.policy_id}</strong><span>{label(policy.scope)}</span><span>{t("Every", "每")} {policy.interval_seconds} {t("seconds", "秒")}</span><span>{t("Keep", "保留份数")} {policy.retain}</span>
        <Button variant="secondary" disabled={!runs.items || runs.items.some(run => run.policy_id === policy.policy_id && run.state === "running")}
          onClick={() => actions.dialog({title:t("Run backup", "执行备份"),act:() => actions.mutate("backups/policies/" + segment(policy.policy_id) + "/runs")})}>{t("Run now", "立即备份")}</Button>
      </div>)}</div>
    </Section>
    <Section title={t("Platform backup history", "平台备份记录")}><Callout error={runs.error} />
      {!runs.items && !runs.error && <p role="status">{t("Loading backup runs…", "正在加载备份记录…")}</p>}
      {runs.items?.length === 0 && <EmptyState icon={<Archive size={18} />} title={t("No backup history", "暂无备份记录")}
        description={t("Scheduled and manual backups appear here once they start.", "计划备份和手动备份开始后，可在此查看进度。")} />}
      <div className="rows">{runs.items?.map(run => <div className="row" key={run.backup_id}>
        <strong>{hasOpaqueID(run.policy_id) ? label(run.scope) : run.policy_id}</strong><State value={run.state}/><span>{time(run.started_at)}</span>
        {run.failure_code && <span>{label(run.failure_code)}</span>}
      </div>)}</div>
    </Section>
    </>}
  </>
}

function operationStage(item: Operation) {
  if (!item.stage || item.stage === item.state) return
  if (item.state === "succeeded" && ["complete", "completed", "done"].includes(item.stage)) return
  return label(item.stage)
}

function Operations({ actions, revision, id, operationIds, machines }: Omit<Props, "tab">) {
  const [lookup, setLookup] = useState("")
  useEffect(() => setLookup(""), [id])
  const [restores, setRestores] = useState(false)
  const op = useOperation(id, revision)
  const all = useCollection<Operation>(restores ? "restores" : "operations", revision)
  return <>
    <Section title={t("Operation lookup", "查找操作")}><form className="inline-form" onSubmit={event => {
      event.preventDefault()
      location.hash = "/operations/" + segment(lookup.trim())
    }}><label htmlFor="operation-id">{t("Operation ID", "操作 ID")}</label><input id="operation-id" value={lookup} onChange={event => setLookup(event.target.value)} required /><button>{t("Find", "查找")}</button></form>
      <Callout error={op?.error} />
      {id && !op?.item && !op?.error && <p role="status">{t("Loading operation…", "正在加载操作…")}</p>}
      {op?.item && <OperationDetail machines={machines} item={op.item} actions={actions} revision={revision} observationLost={Boolean(op.error)} />}
    </Section>
    <Section title={t("Operation history", "操作记录")} actions={<select aria-label={t("Operation history filter", "筛选操作记录")} value={restores ? "restores" : "all"} onChange={event => setRestores(event.target.value === "restores")}>
      <option value="all">{t("All operations", "全部操作")}</option><option value="restores">{t("Restores", "恢复操作")}</option>
    </select>}>
      <Callout error={all.error} />
      {!all.items && !all.error && <p role="status">{t("Loading operations…", "正在加载操作…")}</p>}
      <div className="rows">{all.items ? all.items.map(item => {
        const machineId = item.machine_id ?? item.source_machine_id
        const timestamp = item.updated_at ?? item.created_at
        const stage = operationStage(item)
        return <div key={item.operation_id} className={styles.operationRow}>
          <a href={"#/operations/" + segment(item.operation_id)}>{operationAction(item.kind)}</a>
          <span>{item.machine_name || operationTarget(machines, machineId)}</span>
          <span><State value={item.state} />{stage && <small>{stage}</small>}</span>
          <time dateTime={timestamp} title={time(timestamp)}>{timestamp ? new Date(timestamp).toLocaleTimeString(locale(), {hour12: false}) : "—"}</time>
        </div>
      }) : !restores && operationIds.map(item => <div key={item} className="row"><a href={"#/operations/" + segment(item)}>{t("View operation", "查看操作")}</a></div>)}</div>
      {all.items && !all.items.length && <EmptyState icon={<FileClock size={18} />} title={restores ? t("No restores yet", "暂无恢复记录") : t("No recent operations", "暂无操作记录")}
        description={restores ? t("Restore a saved machine to see its progress here.", "从备份恢复机器后，可在此查看进度。") : t("Machine changes and their results appear here.", "在此查看机器变更及其结果。")} />}
    </Section>
  </>
}

function OperationDetail({ item, actions, revision, observationLost, machines }: {
  item: Operation; machines?: Machine[]; actions: Actions; revision: number; observationLost: boolean
}) {
  const { requested_memory_fork_backend: requested, selected_memory_fork_backend: selected,
    memory_fork_profile: profile, ...otherResult } = item.result ?? {}
  const journal = useMigrationJournal(item, revision)
  const migration = item.kind === "machine_migrate"
  const managedCapture = isManagedSnapshotCapture(item)
  const active = !terminalStates.has(item.state)
  const transfer = item.kind === "snapshot_archive" || item.kind === "snapshot_unarchive"
  const activeTransfer = transfer && active && item.stage !== "cancelling_transfer"
  const activeCapture = managedCapture && active && item.stage !== "automation_snapshot_cancelling"
  const recover = item.state === "recovery_required"
  const cancelMigration = migration && (active || recover) && !journal.error &&
    journal.data?.decision === "pending" && !journal.data.cancel_requested
  const activeFork = (item.kind === "fork_batch" || item.kind === "independent_fork") &&
    (item.state === "dispatching" || item.state === "observing") && item.children?.some(child => child.state === "pending") &&
    !["fork_cancel_requested", "fork_retry", "worker_fork_retry"].includes(item.stage)
  const retryFork = item.source_lock_released && (item.state === "succeeded" || item.state === "failed") &&
    item.children?.some(child => child.error_code === "NATIVE_CHILD_ABORTED")
  const retryTransfer = transfer && (item.state === "failed" || item.state === "cancelled") && item.effect === "none"
  const cancel = migration ? cancelMigration : (item.state === "queued" && item.kind !== "wake") ||
    activeFork || activeCapture || activeTransfer
  const bucket = item.kind === "bucket_storage" && item.result && typeof item.result.status === "string"
    ? item.result as unknown as Omit<BucketStorageStatus, "bucket_supported"> : undefined

  const cancelTitle = activeFork ? t("Cancel pending targets", "取消待处理目标")
    : migration ? t("Cancel migration", "取消迁移")
    : managedCapture ? t("Cancel managed capture", "取消托管快照")
    : transfer ? t("Cancel transfer", "取消传输")
    : item.kind === "vm_restore" || item.kind === "restore" ? t("Cancel restore", "取消恢复")
    : t("Cancel operation", "取消操作")
  const cancelDescription = activeFork ? t("The Worker will cancel targets that have not committed. You can follow each target in this operation.", "工作节点将取消尚未提交的目标。你可以在此查看各目标的进度。")
    : migration ? t("Cancellation depends on the current owner decision. Follow this operation until the source and target are settled.", "能否取消取决于当前归属判定。请在此查看源端和目标端的最终状态。")
    : managedCapture ? t("Follow this operation to see whether the Worker cancels the capture or finishes a durable StatePoint.", "请在此确认工作节点是否已取消快照，或已保存持久化状态点。")
    : transfer ? t("Follow this operation while the Worker settles the transfer and cleans up its staged data.", "请在此查看传输取消和临时数据清理进度。")
    : undefined
  const apply = async (action: "cancel" | "reconcile" | "retry") => {
    const original = await api.getOperation(item.operation_id)
    return actions.mutate(operation(original.operation_id) + "/" + action, {}, action === "retry" ? { revision: original.revision } : undefined)
  }

  return <>
    <p role="status"><State value={item.state} />
      {observationLost && active ? <> · {t("Reconnecting to the original operation", "正在重新连接到原操作")}</>
        : (item.effect === "unknown" || item.effect === "partial") && <> · {operationOutcome(item)}</>}</p>
    <Details value={{
      [t("Action", "操作")]: operationAction(item.kind),
      ...(operationStage(item) ? { [t("Stage", "阶段")]: operationStage(item) } : {}),
      [t("Machine", "机器")]: item.machine_name || operationTarget(machines, item.machine_id ?? item.source_machine_id),
      [t("Updated", "更新时间")]: time(item.updated_at ?? item.created_at),
      [t("Binding generation", "绑定代次")]: item.binding_generation,
      ...(item.worker_id && !hasOpaqueID(item.worker_id) ? { [t("Worker", "工作节点")]: item.worker_id } : {}),
      [t("Effect", "影响")]: label(item.effect),
      ...(item.source_disposition ? { [t("Source disposition", "源端状态")]: label(item.source_disposition) } : {}),
      ...(item.source_lock_released != null ? { [t("Source lock released", "源端锁已释放")]: item.source_lock_released ? t("Yes", "是") : t("No", "否") } : {}),
      ...(requested ? { requested_memory_fork_backend: memoryForkBackendLabel(requested) } : {}),
      ...(selected ? { selected_memory_fork_backend: memoryForkBackendLabel(selected) } : {}),
      ...(profile ? { memory_fork_profile: memoryForkProfileLabel(profile) } : {}),
    }} />
    {item.error && !journal.data?.error && <div className="callout" role="alert">
      <strong>{item.error.code}</strong><span>{friendlyText(item.error.message)}</span><span>{t("Effect", "影响")} {item.error.effect ?? item.effect}</span>
      {item.error.reason_code && <span>{item.error.reason_code}</span>}
      {item.error.retry && <span>{t("Retry", "重试")} {label(item.error.retry)}</span>}
    </div>}
    {migration && <MigrationJournalDetails {...journal} />}
    {bucket && <BucketResult status={bucket} />}
    <BackupRestoreResult item={item} />
    <SnapshotAutomationResult item={item} />
    {transfer && <SnapshotTransferStatus operation={item.operation_id} revision={item.revision} link={false} />}
    {item.result != null && !bucket && !journal.data && (Object.keys(otherResult).length > 0 || !(requested || selected || profile)) &&
      <details className="disclosure"><summary>{t("Result fields", "结果详情")}</summary><Records value={otherResult} /></details>}
    {Boolean(item.children?.length) && <div className="rows" aria-label={t("Forked machines", "派生机器")}>
      {item.children?.map(child => <div className="row" key={child.ordinal}>
        {child.state === "ready" ? <a href={"#/machines/" + segment(child.machine_id)}>{operationTarget(machines, child.machine_id)}</a> : <span>{operationTarget(machines, child.machine_id)}</span>}
        <State value={child.state} />
        {child.attempt > 0 && <span>{t("Attempt", "尝试次数")} {child.attempt + 1}</span>}
        {child.resource_independence && <span>{t("Resource independence", "资源独立性")} {child.resource_independence}</span>}
        {child.error_code && <code>{child.error_code}</code>}
      </div>)}
    </div>}
    {(retryFork || retryTransfer || recover || cancel) && <div className="panel-footer actions">
      {(retryFork || retryTransfer) && <button disabled={observationLost} onClick={() => actions.dialog({
        title: retryFork ? t("Retry failed fork targets", "重试派生失败的目标") : t("Retry snapshot transfer", "重试快照传输"),
        description: retryFork ? t("Start a new attempt for each eligible failed target using the original captured state.", "使用原始快照状态，重新处理符合条件的失败目标。") :
          t("Start a new transfer attempt under this operation ID.", "使用此操作 ID 重新传输。"),
        act: () => apply("retry"),
      })}>{retryFork ? t("Retry failed targets", "重试失败目标") : t("Retry transfer", "重试传输")}</button>}
      {recover && <button disabled={observationLost} onClick={() => actions.dialog({
        title: t("Reconcile operation", "恢复操作"), description: t("Resume reconciliation for this operation ID.", "继续核对此操作的状态并恢复执行。"),
        act: () => apply("reconcile"),
      })}>{t("Reconcile", "恢复执行")}</button>}
      {cancel && <button disabled={observationLost} onClick={() => actions.dialog({
        title: cancelTitle, destructive: true, description: cancelDescription,
        act: () => apply("cancel"),
      })}>{cancelTitle}</button>}
    </div>}
  </>
}

function bootLabel(mode?: unknown) {
  if (mode === "system") return t("System VM", "系统虚拟机")
  if (mode === "oci") return "OCI"
  return typeof mode === "string" ? mode : "—"
}

function Diagnostics({ actions, revision, machines }: Pick<Props, "actions" | "revision" | "machines">) {
  const status = useRemote<Control>("control", revision)
  const profiles = useCollection<RuntimeProfile>("runtime-profiles", revision)
  const metrics = useRemote<SystemMetrics>("system/metrics", revision)
  const availability = metricAvailability(metrics.data)
  const measured = (value?: number) => availability !== "unknown" && availability !== "unavailable" ? metricNumber(value) : undefined
  const diagnostic = useRemote<Record<string, unknown>>("system/diagnostics", revision)
  const [machineId, setMachineId] = useState("")
  const recent = useRemote<Page<Operation>>("operations?limit=100", revision)
  const [operationId, setOperationId] = useState("")
  const [filter, setFilter] = useState("")
  const focused = useRemote<Record<string, unknown>>(filter ? "system/diagnostics?" + filter : "", revision)
  const control = status.data
  return <>
    <Section title={t("Control status", "控制服务状态")}><Callout error={status.error} />
      {control && <><Details value={{
        [t("Virtual machine service", "虚拟机服务")]: control.runtime_ready ? t("Ready", "就绪") : t("Unavailable", "不可用"),
        [t("Maintenance mode", "维护模式")]: control.maintenance ? t("Enabled", "已开启") : t("Disabled", "已关闭"),
        [t("Default boot mode", "默认启动模式")]: bootLabel(control.default_boot_mode),
      }} />
        <details className="disclosure"><summary>{t("Technical details", "技术详情")}</summary><Details value={{
          [t("Engine version", "引擎版本")]: control.runtime_version, [t("Build", "构建版本")]: control.build, [t("Installation ID", "安装 ID")]: control.installation_id,
        }} /></details></>}
    </Section>
    <Capabilities values={control?.capabilities} />
    <Workers actions={actions} revision={revision} />
    <Section title={t("Virtual machine engines", "虚拟机引擎")}>
      <Callout error={profiles.error} />
      {profiles.items?.length === 0 && <EmptyState icon={<Server size={18} />} title={t("No engines connected", "暂无已连接的引擎")}
        description={t("Connect a worker to start and manage virtual machines.", "连接工作节点后即可启动和管理虚拟机。")} />}
      {profiles.items?.map((profile, index) => <div className="service-row" key={profile.runtime_instance_id}>
        <div className="row"><Server size={16} aria-hidden="true" /><strong>{runtimeLabel(profile, index)}</strong>
          {profile.status !== "unknown" && <State value={profile.status} />}</div>
        <details className="disclosure"><summary>{t("Technical details", "技术详情")}</summary><Details value={{
          [t("Runtime instance", "运行时实例")]: profile.runtime_instance_id,
          [t("Boot profiles", "启动协议")]: profile.boot_profiles?.join(", "),
          [t("Runtime bundle", "运行时包")]: profile.runtime_bundle_id, [t("State reader", "状态读取器")]: profile.state_reader_id,
          [t("Verification", "验证状态")]: ["unknown", "unverified"].includes(profile.verification_status) ? t("No verification result reported") : label(profile.verification_status), [t("Security", "安全状态")]: label(profile.security_status),
          [t("Running", "运行中")]: profile.running_bindings, [t("Standby", "待机")]: profile.standby_bindings,
          [t("Hibernated", "休眠")]: profile.hibernated_bindings, [t("Binding references", "绑定引用")]: profile.bundle_binding_refs,
          [t("Snapshot references", "快照引用")]: profile.bundle_snapshot_refs,
        }} />
        </details>
      </div>)}
    </Section>
    <Section title={t("Runtime metrics", "运行时指标")}>
      <Callout error={metrics.error} />
      {metrics.data ? <Details value={{
        ...(availability !== "unknown" ? { [t("Availability", "可用性")]: availability === "partial" ? t("Partially available", "部分可用") : label(availability) } : {}),
        [t("Scope", "范围")]: metrics.data.scope && label(metrics.data.scope),
        [t("Source", "数据来源")]: metrics.data.source && label(metrics.data.source),
        [t("Last observation", "最近采样")]: time(metrics.data.observed_at),
        [t("Allocated vCPU", "已分配 vCPU")]: measured(metrics.data.allocated_cpus),
        [t("Allocated memory (MB)", "已分配内存（MB）")]: measured(metrics.data.allocated_memory_mb),
        [t("CPU in use (vCPU)", "已用 CPU（vCPU）")]: measured(metrics.data.used_cpus),
        [t("Memory usage (MB)", "已用内存（MB）")]: measured(metrics.data.used_memory_mb),
        [t("Disk usage (GB)", "已用磁盘（GB）")]: measured(metrics.data.used_disk_gb),
      }} /> : !metrics.error && <p role="status">{t("Loading runtime metrics…", "正在加载运行时指标…")}</p>}
    </Section>
    {metrics.data?.issues && Object.keys(metrics.data.issues).length > 0 && <details className="disclosure">
      <summary>{t("Collector notes", "采集说明")}</summary>
      <ul>{Object.entries(metrics.data.issues).map(([field, issue]) => <li key={field}><strong>{label(field)}</strong> · {friendlyText(issue.message)}</li>)}</ul>
    </details>}
    <Section title={t("Diagnostics", "诊断")}>
      <form className="field-actions" onSubmit={event => {
        event.preventDefault()
        const filters = new URLSearchParams()
        const form = new FormData(event.currentTarget)
        if (machineId) filters.set("machine_id", machineId === "custom" ? str(form, "machine_ref").trim() : machineId)
        if (operationId) filters.set("operation_id", operationId === "custom" ? str(form, "operation_ref").trim() : operationId)
        setFilter(filters.toString())
      }}>
        <label className="field">{t("Machine", "机器")}
          <select value={machineId} onChange={event => { setMachineId(event.target.value); setOperationId("") }}>
            <option value="">{t("All machines", "全部机器")}</option>
            {machines?.map(machine => <option key={machine.machine_id} value={machine.machine_id}>{machine.name}</option>)}
            <option value="custom">{t("Enter a machine reference…", "输入机器标识…")}</option>
          </select>
        </label>
        {machineId === "custom" && <label className="field">{t("Machine reference", "机器标识")}<input name="machine_ref" required autoComplete="off" /></label>}
        <label className="field">{t("Operation", "操作")}
          <select value={operationId} onChange={event => setOperationId(event.target.value)}>
            <option value="">{t("All operations", "全部操作")}</option>
            {recent.data?.items.filter(op => !machineId || op.machine_id === machineId || op.source_machine_id === machineId)
              .map(op => <option key={op.operation_id} value={op.operation_id}>
                {operationAction(op.kind)} · {operationTarget(machines, op.machine_id ?? op.source_machine_id)} · {time(op.created_at)}
              </option>)}
            <option value="custom">{t("Enter an operation reference…", "输入操作标识…")}</option>
          </select>
        </label>
        {operationId === "custom" && <label className="field">{t("Operation reference", "操作标识")}<input name="operation_ref" required autoComplete="off" /></label>}
        <button>{t("Filter", "筛选")}</button>
      </form>
      <Callout error={filter ? focused.error : diagnostic.error} />
      <details className="disclosure"><summary>{t("Diagnostic report", "诊断报告")}</summary><Records value={filter ? focused.data : diagnostic.data} /></details>
    </Section>
  </>
}

type Template = { spec?: { boot_mode?: string; managed_ssh?: boolean; desktop_profile?: string }; id?: string; template_id?: string; name: string; version: number; image_digest: string; guest_release?: string; [key: string]: unknown }
function Templates({ actions, revision, id }: Omit<Props, "tab">) {
  const list = useCollection<Template>("templates", revision)
  type Pool = { items: (WarmPoolStatus & { target_ready?: number })[]; revision?: number }
  const [pool, setPool] = useState<Pool>()
  const [readError, setReadError] = useState<unknown>()
  const [actionError, setActionError] = useState<unknown>()
  const [pending, setPending] = useState<"warm" | "drain">()
  const [receipt, setReceipt] = useState<"warm" | "drain">()
  const polling = useRef(false)
  type Profile = Pick<WarmPoolStatus, "template_id" | "runtime_instance_id" | "cpu_count" | "memory_mib" | "memory_fork_profile">
  const warmCheck = useRef<{ profile?: Profile; until: number } | undefined>(undefined)
  useEffect(() => {
    const abort = new AbortController()
    let timer: number
    async function read() {
      try {
        const next = await api.get<Pool>("warm-pool", abort.signal)
        if (abort.signal.aborted) return
        setPool(next)
        setReadError(undefined)
        // A warm request wakes the scheduler before it allocates the first slot.
        const check = warmCheck.current
        const profile = check?.profile
        const awaitingStart = check && Date.now() < check.until && next.items.some(slot =>
          (!profile || slot.template_id === profile.template_id && slot.runtime_instance_id === profile.runtime_instance_id
            && slot.cpu_count === profile.cpu_count && slot.memory_mib === profile.memory_mib && slot.memory_fork_profile === profile.memory_fork_profile)
          && (slot.status === "idle" || slot.status === "ready") && slot.ready_slots < (slot.target_ready ?? 1))
        if (!awaitingStart) warmCheck.current = undefined
        polling.current = Boolean(awaitingStart) || next.items.some(slot => slot.warming_slots > 0 || slot.draining_slots > 0)
        if (!polling.current) return
      } catch (error) {
        if (abort.signal.aborted) return
        setReadError(error)
        if (!polling.current || error instanceof PlatformError && [401, 403, 404, 405].includes(error.status)) return
      }
      timer = window.setTimeout(read, 2000)
    }
    void read()
    return () => { abort.abort(); window.clearTimeout(timer) }
  }, [revision])

  async function request(action: "warm" | "drain", slot?: WarmPoolStatus) {
    const profile: Profile | undefined = slot && {
      template_id: slot.template_id, runtime_instance_id: slot.runtime_instance_id, cpu_count: slot.cpu_count,
      memory_mib: slot.memory_mib, memory_fork_profile: slot.memory_fork_profile,
    }
    setPending(action)
    setReceipt(undefined)
    setActionError(undefined)
    try {
      const result = await actions.mutate<Pick<Pool, "items">>("warm-pool/" + action, { profile })
      warmCheck.current = action === "warm" ? { profile, until: Date.now() + 30000 } : undefined
      polling.current = action === "warm" || result.items.some(slot => slot.warming_slots > 0 || slot.draining_slots > 0)
      setPool(previous => ({ ...previous, items: result.items }))
      setReceipt(action)
    } finally { setPending(undefined) }
  }
  const warm = (slot?: WarmPoolStatus) => { void request("warm", slot).catch(setActionError) }
  const drain = (slot?: WarmPoolStatus) => actions.dialog({
    title: slot ? t("Drain warm-pool profile", "清空选中的预热规格") : t("Drain warm pool", "清空预热池"),
    description: slot ? t(`Drain the idle instances for this ${slot.cpu_count} vCPU / ${slot.memory_mib} MiB profile and pause its automatic warming.`, `回收该 ${slot.cpu_count} vCPU / ${slot.memory_mib} MiB 规格的空闲预热实例，并暂停此规格的自动预热。`)
      : t("Reclaim all idle warm-pool standby instances and pause automatic pre-warming until you warm the pool again.", "回收预热池中的空闲待机实例，并暂停自动预热。再次预热后将恢复。"),
    submit: t("Drain", "清空"), destructive: true, act: () => request("drain", slot),
  })
  return <>
    <Section title={t("Instant start", "快速启动")} actions={pool?.items.length ? <>
      <button disabled={!!pending} onClick={() => warm()}>{t("Warm all", "全部预热")}</button>
      <button disabled={!!pending} onClick={() => drain()}>{t("Drain all", "全部清空")}</button>
    </> : undefined}>
      <Callout error={actionError ?? readError} />
      {!pool && !readError && <p role="status">{t("Loading warm pool status…", "正在加载预热池状态…")}</p>}
      {(pending || receipt) && <p role="status">{pending ? t("Sending request…") :
        t(receipt === "warm" ? "Warm request accepted." : "Drain request accepted.")}</p>}
      <p>{t("Keep spare machines ready so new machines can start faster.", "提前准备空闲机器，新建时可更快进入系统。")}</p>
      <WarmPoolProfiles templates={list.items} slots={pool?.items} configRevision={pool?.revision} revision={revision}
        actions={actions} focus={id === "warm-pool"} busy={!!pending} warm={warm} drain={drain} />
    </Section>
    <Section title={t("Template versions", "模板版本")} actions={<button className="primary" onClick={() => actions.dialog({
    title: t("Register template", "注册模板"),
    fields: [
      { name: "template_id", label: t("Template ID", "模板 ID"), required: true },
      { name: "name", label: t("Name", "名称"), required: true },
      { name: "version", label: t("Version", "版本"), type: "number", min: 1, value: 1, required: true },
      { name: "image_digest", label: t("OCI image reference with digest", "OCI 镜像引用（含摘要）"), required: true }
    ],
    act: form => actions.mutate("templates", {
      template_id: str(form, "template_id"), name: str(form, "name"), version: num(form, "version"), image_digest: str(form, "image_digest")
    })
  })}>{t("Register template", "注册模板")}</button>}>
    <Callout error={list.error} />
    {!list.items && !list.error && <p role="status">{t("Loading templates…", "正在加载模板…")}</p>}
    {list.items?.length === 0 && <EmptyState icon={<Layers3 size={18} />} title={t("No templates yet", "暂无模板")}
        description={t("Register a template to make it available when creating machines.", "注册模板后，即可用它创建机器。")} />}
    <div className="rows">{list.items?.map(item => <div key={item.template_id ?? item.id} className="service-row">
      <div className="row"><strong>{item.name}</strong>
        <span className="state neutral">v{item.version}</span>
        <span className="state neutral">{item.spec?.boot_mode === "system" ? t("System VM", "系统虚拟机") : "OCI"}</span>
        {item.spec?.managed_ssh && <span className="state neutral">{t("Managed SSH", "托管 SSH")}</span>}
      </div>
      {(item.spec || item.image_digest) && <details className="disclosure"><summary>{t("Technical details", "技术详情")}</summary>
        {item.image_digest && <CopyValue value={item.image_digest} caption={t("Copy image digest", "复制镜像摘要")} />}
        {item.spec && <Records value={item.spec} />}
      </details>}
    </div>)}</div>
  </Section>
  </>
}

type Credential = { id?: string; token_id?: string; credential_id?: string; ssh_key_id?: string; revision?: number; label?: string; scope?: unknown; revoked_at?: string; created_at?: string; [key: string]: unknown }
function ApplyDefaults({ actions, revision, defaultRevision, machines: inventory }: Pick<Props, "actions" | "revision" | "machines"> & { defaultRevision: number }) {
  const [open, setOpen] = useState(false)
  const [pages, setPages] = useState([""])
  const [selected, setSelected] = useState<Record<string, number>>({})
  const [receipt, setReceipt] = useState<PolicyApplication>()
  const cursor = pages[pages.length - 1]
  const machines = useRemote<Page<Machine>>(open ? "machines?limit=25&cursor=" + encodeURIComponent(cursor) : "", revision)
  const result = useRemote<PolicyApplication>(receipt ? "lifecycle-policy-applications/" + segment(receipt.application_id) : "", revision)
  const current = result.data ?? receipt
  const targets = Object.entries(selected).map(([machine_id, expected_revision]) => ({ machine_id, expected_revision }))
  return <details className="disclosure" onToggle={event => setOpen(event.currentTarget.open)}>
    <summary>{t("Apply defaults to existing machines", "将默认策略应用到现有机器")}</summary>
    <Callout error={machines.error} />
    <div className="rows">{machines.data?.items.map(machine => <label className="row" key={machine.machine_id}>
      <input type="checkbox" checked={Object.hasOwn(selected, machine.machine_id)}
        disabled={!machine.lifecycle_policy?.supported || (!Object.hasOwn(selected, machine.machine_id) && targets.length >= 256)}
        onChange={event => {
          const add = event.currentTarget.checked
          setSelected(previous => {
            const next = { ...previous }
            if (add) next[machine.machine_id] = machine.revision
            else delete next[machine.machine_id]
            return next
          })
        }} />
      <strong>{machine.name}</strong>
      <span>{machine.lifecycle_policy?.supported ? t("Revision ", "版本") + machine.revision : t("Policy unavailable", "策略不可用")}</span>
    </label>)}</div>
    <div className="actions">
      {pages.length > 1 && <button onClick={() => setPages(pages.slice(0, -1))}>{t("Previous", "上一页")}</button>}
      {machines.data?.next_cursor && <button onClick={() => setPages([...pages, machines.data!.next_cursor!])}>{t("Next", "下一页")}</button>}
      <button disabled={targets.length === 0} onClick={() => actions.dialog({
        title: t("Apply lifecycle defaults", "应用默认生命周期策略"), submit: t("Apply to selected machines", "应用到所选机器"),
        description: t(`Replace lifecycle overrides on ${targets.length} selected machine(s) with default revision ${defaultRevision}.`, `将所选 ${targets.length} 台机器的自定义策略替换为默认版本 ${defaultRevision}。`),
        act: async () => {
          const applied = await actions.mutate<PolicyApplication>("lifecycle-policy-applications", {
            default_policy_revision: defaultRevision, machines: targets,
          })
          setReceipt(applied)
          setSelected({})
        },
      })}>{t("Apply to selected machines (", "应用到所选机器 (")}{targets.length})</button>
    </div>
    {current && <div aria-live="polite">
      <p>{t("Default revision", "默认版本")} {current.default_policy_revision}</p>
      <Callout error={result.error} />
      <div className="rows">{current.machines.map(m => <div className="row" key={m.machine_id}>
        <span>{operationTarget(inventory, m.machine_id)}</span><State value={m.state}/>{m.reason && <span>{label(m.reason)}</span>}
      </div>)}</div>
      {!current.complete && <button onClick={actions.refresh}>{t("Refresh results", "刷新结果")}</button>}
    </div>}
  </details>
}

function LifecycleDefaults({ policy, advanced }: { policy: LifecyclePolicy; advanced: boolean }) {
  const duration = (seconds: number) => seconds > 0 && seconds % 60 === 0
    ? t(`${seconds / 60} min`, `${seconds / 60} 分钟`) : t(`${seconds} s`, `${seconds} 秒`)
  const wake = policy.wake_conditions
  const triggers = [wake.api_access && "API", wake.service_access && t("Service", "服务"), wake.private_network_packet && t("Network", "网络")].filter(Boolean)
  return <Details value={{
    [t("Auto standby", "自动待机")]: policy.auto_standby ? duration(policy.standby_after_seconds) : t("Off", "关闭"),
    [t("Auto hibernate", "自动休眠")]: policy.auto_hibernate ? duration(policy.hibernate_after_seconds) : t("Off", "关闭"),
    ...(advanced && {
    [t("Wake on", "唤醒条件")]: triggers.join(t(", ", "、")) || t("None", "无"),
    [t("Keep running", "持续运行")]: policy.keep_running ? t("On", "开启") : t("Off", "关闭"),
    [t("Pressure reclaim", "内存压力回收")]: policy.pressure_reclaim === "idle_only" ? t("Idle machines", "空闲机器") : t("Off", "关闭"),
    [t("Reclaim priority", "回收优先级")]: policy.reclaim_priority,
    [t("Minimum runtime after wake", "唤醒后最短运行时间")]: duration(policy.min_running_after_wake_seconds),
    [t("Retry interval", "重试间隔")]: duration(policy.retry_backoff_seconds),
    [t("Allow cold start", "允许冷启动")]: wake.allow_cold_start ? t("Yes", "是") : t("No", "否"),
    }),
  }} />
}

function Settings({ actions, revision, machines }: Omit<Props, "tab">) {
  const advanced = useAdvancedMode()
  const settings = useRemote<Record<string, unknown> & NetworkDefaults & { default_lifecycle_policy?: LifecyclePolicy }>("system/settings", revision)
  const networks = useCollection<PrivateNetwork>(advanced ? "networks" : "", revision)
  const networkIDs = Array.from(new Set((networks.items ?? []).map(network => network.network_id)))
  const keys = useCollection<Credential>("ssh-keys", revision)
  const certificates = useCollection<Credential>("client-certificates", revision)
  const [certificate, setCertificate] = useState<{ certificate_id: string; certificate_pem: string; expires_at: string }>()
  const credentialRows = (items: Credential[] | undefined, path: string) => items?.map(item => {
    const id = item.id ?? item.credential_id ?? item.token_id ?? item.ssh_key_id
    return <div key={id} className="row"><strong>{item.label || (path === "ssh-keys" ? t("SSH key", "SSH 密钥") : t("Client certificate", "客户端证书"))}</strong>{item.scope != null && <details><summary>{t("Scope", "作用范围")}</summary><Records value={item.scope} /></details>}
      {id && !item.revoked_at && <button className="quiet-danger" onClick={() => actions.dialog({
        title: path === "ssh-keys" ? t("Remove SSH key", "移除 SSH 密钥") : t("Revoke certificate", "吊销证书"), destructive: true,
        act: () => actions.mutate(path + "/" + segment(id), {}, { method: "DELETE", revision: item.revision })
      })}>{path === "ssh-keys" ? t("Remove", "移除") : t("Revoke", "吊销")}</button>}
    </div>
  })
  return <div className={styles.settings}>
    <h2 className={styles.zoneTitle}>{t("Devices", "设备")}</h2>
    <ClientPairCode />
    <h2 className={styles.zoneTitle}>{t("Workspace and access")}</h2>
    <Callout error={settings.error} />
    {certificate && <Section title={t("Issued certificate", "已签发的证书")} actions={<button onClick={() => setCertificate(undefined)}>{t("Dismiss", "关闭")}</button>}>
      <Details value={{ [t("Expires", "有效期至")]: time(certificate.expires_at) }} />
      <details className="disclosure"><summary>{t("Certificate PEM", "证书 PEM")}</summary><CopyValue value={certificate.certificate_pem} caption={t("Copy certificate", "复制证书")} /></details>
    </Section>}
    {settings.data?.default_lifecycle_policy && <Section title={t("Default lifecycle policy", "默认生命周期策略")} actions={<button onClick={() => actions.dialog({
      title: t("Edit default lifecycle policy", "编辑默认生命周期策略"), submit: t("Save", "保存"), sheet: true,
      fields: policyFields(settings.data!.default_lifecycle_policy!, advanced),
      act: form => actions.mutate("system/settings", { default_lifecycle_policy: policyInput(form, advanced) },
        { method: "PATCH", revision: Number(settings.data!.revision) }),
    })}>{t("Edit defaults", "编辑默认值")}</button>}>
      {advanced && <p>{t(`New machines inherit default revision ${settings.data.default_lifecycle_revision}.`, `新机器将使用默认策略版本 ${settings.data.default_lifecycle_revision}。`)}</p>}
      <LifecycleDefaults policy={settings.data.default_lifecycle_policy} advanced={advanced} />
      {advanced && <ApplyDefaults machines={machines} actions={actions} revision={revision} defaultRevision={Number(settings.data.default_lifecycle_revision)} />}
    </Section>}
    <div className={styles.credentials}>
      <Section title={t("SSH public keys", "SSH 公钥")} actions={<button onClick={() => actions.dialog({
        title: t("Add SSH public key", "添加 SSH 公钥"),
        fields: [{ name: "label", label: t("Label", "标签"), required: true }, { name: "public_key", label: t("OpenSSH public key", "OpenSSH 公钥"), type: "textarea", required: true }],
        act: form => actions.mutate("ssh-keys", { label: str(form, "label"), public_key: str(form, "public_key") })
      })}>{t("Add key", "添加公钥")}</button>}>
        <Callout error={keys.error} />
        {keys.items?.length === 0 && <p>{t("No SSH keys", "暂无 SSH 公钥")}</p>}
        {!keys.items && !keys.error && <p role="status">{t("Loading SSH public keys…", "正在加载 SSH 公钥…")}</p>}
        <div className="rows">{credentialRows(keys.items, "ssh-keys")}</div>
      </Section>
      <Section title={t("TCP client certificates", "TCP 客户端证书")} actions={<button onClick={() => actions.dialog({
        title: t("Issue client certificate", "签发客户端证书"),
        fields: [
          { name: "csr", label: t("Certificate signing request (PEM)", "证书签名请求（PEM）"), type: "textarea", required: true },
          { name: "service_id", label: t("Service ID", "服务 ID"), required: true },
          { name: "ttl_seconds", label: t("Validity (seconds)", "有效期（秒）"), type: "number", min: 1, value: 3600, required: true }
        ],
        act: async form => setCertificate(await actions.mutate("client-certificates", {
          csr: str(form, "csr"), scope: { service_ids: [str(form, "service_id")] }, ttl_seconds: Number(str(form, "ttl_seconds"))
        }))
      })}>{t("Issue certificate", "签发证书")}</button>}>
        <Callout error={certificates.error} />
        {certificates.items?.length === 0 && <p>{t("No client certificates", "暂无客户端证书")}</p>}
        {!certificates.items && !certificates.error && <p role="status">{t("Loading client certificates…", "正在加载客户端证书…")}</p>}
        <div className="rows">{credentialRows(certificates.items, "client-certificates")}</div>
      </Section>
    </div>
    <Section title={t("Advanced mode", "高级模式")} actions={
      <SettingsSwitch checked={advanced} label={t("Advanced mode", "高级模式")}
        description="advanced-mode-description" onChange={() => setAdvancedMode(!advanced)} />}>
      <p id="advanced-mode-description">{t("Show runtime settings, templates, operations and diagnostics.")}</p>
    </Section>
    {advanced && <>
      <h2 className={styles.zoneTitle}><span aria-hidden="true">◆ </span>{t("Runtime and scheduling")}</h2>
      <Oversubscription actions={actions} revision={revision} />
      <MemoryOptions actions={actions} revision={revision} />
      <Workers actions={actions} revision={revision} />
      <Section title={t("Platform and network defaults")}>
        <div className={styles.defaults}>
          <div><header><h3>{t("Platform settings", "平台设置")}</h3><button disabled={!settings.data} onClick={() => actions.dialog({
            title: t("Update settings", "更新设置"), submit: t("Save", "保存"),
            fields: [{ name: "default_idle_seconds", label: t("Default idle timeout (seconds)", "默认空闲超时（秒）"), type: "number", min: 1,
              value: typeof settings.data?.default_idle_seconds === "number" ? settings.data.default_idle_seconds : undefined, required: true },
              { name: "default_boot_mode", label: t("Default boot mode", "默认启动模式"), value: String(settings.data?.default_boot_mode ?? "oci"),
                options: [{value: "oci", label: "OCI"}, {value: "system", label: t("System", "系统虚拟机")}] }],
            act: form => actions.mutate("system/settings", { default_idle_seconds: num(form, "default_idle_seconds"), default_boot_mode: str(form, "default_boot_mode") }, {
              method: "PATCH", revision: typeof settings.data?.revision === "number" ? settings.data.revision : undefined
            })
          })}>{t("Update", "更新")}</button></header>
            {!settings.data && !settings.error && <div className={catalog.skeleton} role="status" aria-label={t("Loading settings", "正在加载设置")} />}
            {settings.data && <Details value={{ [t("Revision", "版本")]: settings.data.revision,
              [t("Default boot mode", "默认启动模式")]: bootLabel(settings.data.default_boot_mode),
              [t("Default idle timeout (seconds)", "默认空闲超时（秒）")]: settings.data.default_idle_seconds }} />}
          </div>
          <div><header><h3>{t("Private network defaults", "私有网络默认值")}</h3><button disabled={!settings.data || !networks.items} onClick={() => actions.dialog({
            title: t("Edit private network defaults", "编辑私有网络默认值"), submit: t("Save", "保存"),
            fields: [
              { name: "network_id", label: t("Default private network", "默认私有网络"), value: settings.data?.default_network_id ?? "",
                options: [{value: "", label: t("Use each runtime’s configured network", "使用运行时配置的网络")}, ...networkIDs.map(value => ({value, label: networks.items?.find(network => network.network_id === value)?.cidr || t("Private network", "私有网络")}))] },
              { name: "network_mode", label: t("Default network mode", "默认网络模式"), value: settings.data?.default_network_mode, options: networkModes.map(mode => ({ ...mode, label: t(mode.label) })) },
            ],
            act: form => actions.mutate("system/settings", {
              default_network_id: str(form, "network_id"), default_network_mode: str(form, "network_mode"),
            }, { method: "PATCH", revision: Number(settings.data!.revision) }),
          })}>{t("Edit network defaults", "编辑网络默认值")}</button></header>
            <Callout error={networks.error} />
            {settings.data && <Details value={{ [t("Default private network", "默认私有网络")]: settings.data.default_network_id ? networks.items?.find(network => network.network_id === settings.data?.default_network_id)?.cidr || t("Private network", "私有网络") : t("Runtime default", "运行时默认值"),
              [t("Default network mode", "默认网络模式")]: t(networkModes.find(mode => mode.value === settings.data?.default_network_mode)?.label ?? "—") }} />}
          </div>
        </div>
      </Section>
    </>}
  </div>
}
