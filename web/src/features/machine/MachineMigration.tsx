import { t } from "../../i18n"
import { friendlyText, hasOpaqueID } from "../../display"
import { useState } from "react"
import { Server } from "lucide-react"
import type { Machine, MigrationMilestones, MigrationPrecopySummary, MigrationStatus, Operation, Worker } from "../../../../sdk/typescript/src/index"
import { machine as machinePath, terminalStates } from "../../../../sdk/typescript/src/index"
import type { EnvironmentRevision } from "../../../../sdk/typescript/src/environment"
import { useCollection } from "../../api"
import { bundleBound, Callout, Details, label, machinePowerState, Section, segment, State, str, useRemote } from "../../common"
import { Button } from "../../daytona/button"
import { EmptyState } from "../../ui"
import type { Actions } from "../../main"
import { operationHref, operationOutcome, useOperation } from "../operations/OperationResults"

type Props = { machine: Machine; actions: Actions; revision: number }

const milestoneSteps = (): { key: keyof MigrationMilestones; title: string; group: "service" | "cleanup" }[] => [
  { key: "activated", title: t("Activated", "已激活"), group: "service" },
  { key: "guest_ready", title: t("Guest ready", "客户机就绪"), group: "service" },
  { key: "network_ready", title: t("Network ready", "网络就绪"), group: "service" },
  { key: "cleanup_pending", title: t("Cleanup pending", "等待清理"), group: "cleanup" },
  { key: "completed", title: t("Completed", "已完成"), group: "cleanup" },
]

function formatBytes(bytes?: number) {
  if (typeof bytes !== "number" || !Number.isFinite(bytes)) return "—"
  if (bytes >= 2 ** 30) return `${(bytes / 2 ** 30).toFixed(2)} GiB`
  if (bytes >= 2 ** 20) return `${(bytes / 2 ** 20).toFixed(1)} MiB`
  if (bytes >= 1024) return `${(bytes / 1024).toFixed(1)} KiB`
  return `${bytes} B`
}

export function MachineMigration({ machine, actions, revision }: Props) {
  const [submitted, setSubmitted] = useState<{ machineId: string; operationId: string }>()
  const root = machinePath(machine.machine_id) + "/migrations"
  const source = machine.worker_id || machine.binding?.worker_id
  const workers = useCollection<Worker>(source ? "workers" : "", revision)
  const targets = workers.items?.filter(worker =>
    worker.worker_id !== source && worker.desired_mode === "active" && worker.enrollment_status !== "revoked",
  )
  const power = machinePowerState(machine)
  const live = power === "running" && !machine.live_compute_growth
  const knownMigration = submitted?.machineId === machine.machine_id ? submitted.operationId : undefined
  const operationId = machine.operation_id || knownMigration
  const current = useOperation(operationId, revision)
  const migration = current?.item?.kind === "machine_migrate" ? current.item : undefined
  const recovering = migration?.state === "recovery_required"
  const pending = Boolean(knownMigration && (!migration || !terminalStates.has(migration.state)))
  const blocked = !source || !bundleBound(machine) ? t("Migration requires a managed machine with a known source Worker.", "迁移需要托管机器及可识别的源工作节点。")
    : recovering ? t("Reconcile the original migration before starting another.", "请先处理之前的迁移。")
    : machine.operation_id || pending ? t("Wait for the active machine operation.", "请等待当前机器操作完成。")
    : !["running", "stopped", "hibernated"].includes(power) ? t("Migration requires a running, stopped, or hibernated machine.", "只能迁移正在运行、已停止或已休眠的机器。")
    : undefined

  function start() {
    if (!targets?.length || blocked) return
    actions.dialog({
      title: t("Migrate machine", "迁移机器"),
      description: t("Live migration pre-copies active RAM before briefly pausing the source (~200 ms). Cold migration starts a fresh execution on the target Worker.", "热迁移先预复制内存，再短暂暂停源机器（约 200 毫秒）。冷迁移会在目标节点上重新启动。"),
      submit: t("Start migration", "开始迁移"),
      fields: [
        { name: "target", label: t("Target Worker", "目标工作节点"), value: targets[0].worker_id, required: true,
          options: targets.map((worker, index) => ({ value: worker.worker_id, label: worker.name && !hasOpaqueID(worker.name) ? worker.name : t(`Worker ${index + 1}`, `工作节点 ${index + 1}`) })) },
        { name: "mode", label: t("Migration mode", "迁移模式"), value: live ? "live" : "cold", options: [
          { value: "live", label: t("Live · pre-copy RAM & brief cutover", "热迁移 · 预复制内存并快速切换"), disabled: !live },
          { value: "cold", label: t("Cold · start fresh on target", "冷迁移 · 在目标节点重新启动") },
        ], note: live ? t("The Workers verify target compatibility and stream dirty RAM pages before cutover.", "工作节点会验证兼容性，并在切换前传输已更改的内存页。") :
          t("Live migration requires a running source with Live Compute Growth disabled.", "热迁移需要运行中的源机器，并关闭在线计算资源扩容。") },
      ],
      act: async form => {
        const item = await actions.mutate(root, {
          target_worker_id: str(form, "target"), mode: str(form, "mode"),
        }, { revision: machine.revision })
        setSubmitted({ machineId: machine.machine_id, operationId: item.operation_id })
        return item
      },
    })
  }

  return <Section title={t("Worker migration", "跨节点迁移")} actions={<Button type="button" disabled={Boolean(blocked) || !targets?.length} onClick={start}>{t("Migrate machine", "迁移机器")}</Button>}>
    {source && <p>{t("Current Worker", "当前工作节点")}{" "}<span>{friendlyText(workers.items?.find(worker => worker.worker_id === source)?.name || source)}</span></p>}
    {blocked && <p role="status">{blocked}</p>}
    <Callout error={workers.error} />
    {source && !workers.error && !workers.items && <p role="status">{t("Loading target Workers…", "正在加载目标节点…")}</p>}
    {targets?.length === 0 && <EmptyState icon={<Server size={17} />}
      title={t("No migration targets", "暂无可迁移的目标节点")}
      description={t("Register another active worker to move this machine.", "注册其他工作节点后，即可迁移这台机器。")} />}
    <Callout error={current?.error} />
    {(migration || operationId === knownMigration) && operationId &&
      <p><a href={operationHref(operationId)}>{t("View migration operation", "查看迁移操作")}</a>
        {current?.error ? t(" · Unable to refresh operation", " · 无法刷新操作状态") : migration && <> · {operationOutcome(migration)}</>}</p>}
    {migration && <MigrationJournal item={migration} revision={revision} />}
  </Section>
}

type MigrationJournalStatus = MigrationStatus & {
  boot_environment?: {
    revision: EnvironmentRevision
    execution: { instance_id: string; incarnation_id: string; execution_epoch: number }
  }
}

export function useMigrationJournal(item: Operation, revision: number) {
  const path = item.kind === "machine_migrate" && item.machine_id
    ? machinePath(item.machine_id) + "/migrations/" + segment(item.operation_id)
    : ""
  const journal = useRemote<MigrationJournalStatus>(path, revision + item.revision)
  const confirmed = item.result?.migration_id === item.operation_id ? item.result as unknown as MigrationJournalStatus : undefined
  return { data: journal.data ?? confirmed, error: journal.error }
}

function MigrationJournal({ item, revision }: { item: Operation; revision: number }) {
  const journal = useMigrationJournal(item, revision)
  return <MigrationJournalDetails {...journal} />
}

function MigrationMilestonesPanel({ data }: { data: MigrationJournalStatus }) {
  const milestones = data.milestones
  const hasAnyMilestone = Boolean(milestones && Object.values(milestones).some(v => typeof v === "number" && v > 0))
  if (!hasAnyMilestone && !data.target_available) return null
  const baseTs = milestones?.owner_committed || milestones?.activated || 0
  return <div className="stack" style={{ marginTop: 12 }}>
    <div className="row" style={{ flexWrap: "wrap", gap: 8 }}>
      <strong>{t("Migration milestones", "迁移进度")}</strong>
      {data.target_available ? (
        <span className="state good"><i aria-hidden="true" />
          {t("Target live", "目标已运行")}{typeof data.target_available_ms === "number" ? ` (${data.target_available_ms} ms)` : ""}
        </span>
      ) : data.phase !== "aborted" && (
        <span className="state pending"><i aria-hidden="true" />{t("Switching to target…", "正在切换到目标节点…")}</span>
      )}
      {typeof data.cleanup_completed_ms === "number" ? (
        <span className="state neutral"><i aria-hidden="true" />{t("Source cleanup done (", "源节点清理完成（")}{data.cleanup_completed_ms} ms)</span>
      ) : data.target_available && data.phase !== "completed" && (
        <span className="state info"><i aria-hidden="true" />{t("Background source cleanup running", "正在后台清理源节点")}</span>
      )}
    </div>
    <div className="rows" aria-label={t("Migration milestone stages", "迁移阶段")}>
      {milestoneSteps().map(step => {
        const ts = milestones?.[step.key]
        const reached = Boolean(ts && ts > 0)
        const delta = reached && baseTs > 0 && ts! >= baseTs ? `+${ts! - baseTs} ms` : undefined
        return <div className="row" key={step.key}>
          <State value={reached ? "ready" : "pending"} />
          <strong>{step.title}</strong>
          <span className="subtle">{step.group === "service" ? t("Service availability", "服务可用性") : t("Background cleanup", "后台清理")}</span>
          {delta && <code>{delta}</code>}
        </div>
      })}
    </div>
    {data.cleanup_error && <div className="callout" role="alert">
      <strong>{t("Source cleanup warning (", "源节点清理警告（")}{data.cleanup_error.code})</strong>
      <span>{friendlyText(data.cleanup_error.message)}</span>
    </div>}
  </div>
}

function MigrationPrecopyPanel({ precopy }: { precopy: MigrationPrecopySummary }) {
  const rounds = precopy.rounds ?? []
  return <details className="disclosure" style={{ marginTop: 12 }} open={rounds.length > 0}>
    <summary>
      {t("RAM pre-copy ·", "内存预复制 ·")}{" "}{precopy.completed ? label(precopy.stop_reason ?? "converged") : label(precopy.stop_reason ?? "incomplete")}
      {rounds.length > 0 && ` (${rounds.length} ${rounds.length === 1 ? t("round", "轮") : t("rounds", "轮")}, ${formatBytes(precopy.total_wire_bytes)})`}
    </summary>
    <Details value={{
      status: precopy.completed ? t("Completed", "已完成") : t("Fallback / Incomplete", "已回退 / 未完成"),
      stop_reason: precopy.stop_reason ? label(precopy.stop_reason) : undefined,
      ...(precopy.fallback_reason ? { fallback_reason: precopy.fallback_reason } : {}),
      rounds: rounds.length,
      wire_transferred: formatBytes(precopy.total_wire_bytes),
      precopy_duration: typeof precopy.total_ms === "number" ? `${precopy.total_ms} ms` : undefined,
    }} />
    {rounds.length > 0 && <div className="rows" style={{ marginTop: 8 }}>
      {rounds.map(round => <div className="row" key={round.round}>
        <strong>{t("Round", "轮次")}{" "}{round.round}</strong>
        {typeof round.dirty_pages === "number" && <span>{round.dirty_pages.toLocaleString()}{" "}{t("dirty pages", "个脏页")}</span>}
        {typeof round.wire_chunks === "number" && <span>{round.wire_chunks}{" "}{t("chunks", "个数据块")}</span>}
        <span>{formatBytes(round.wire_bytes)}</span>
        {typeof round.round_ms === "number" && <code>{round.round_ms} ms</code>}
      </div>)}
    </div>}
  </details>
}

export function MigrationJournalDetails({ data, error }: { data?: MigrationJournalStatus; error?: unknown }) {
  const scope = data?.phase === "aborted" ? t("Migration aborted", "迁移已中止")
    : data && ["preparing", "inspect_source"].includes(data.phase) ? t("Awaiting Worker verification", "正在等待工作节点验证")
    : data?.connections === "isolated" ? t("Isolated. Re-establish Guest relay sessions on the target.", "连接已隔离。请在目标节点重新建立客户机中继会话。")
    : data?.connections === "reconnect" ? t("Reconnect. Existing connections require a new session.", "请重新连接。现有连接需要创建新会话。")
    : data?.connections ? label(data.connections) : t("Awaiting Worker verification", "正在等待工作节点验证")
  return <>
    <Callout error={error} />
    {data ? <>
      <Details value={{
        mode: label(data.mode),
        journal_phase: label(data.phase),
        owner_decision: label(data.decision),
        source_owner_epoch: data.expected_owner_epoch,
        target_owner_epoch: data.target_owner_epoch,
        connection_scope: scope,
        downtime: typeof data.pause_ms === "number" ? data.pause_ms.toLocaleString() + t(" ms measured", " 毫秒（实测）") :
          data.phase === "aborted" ? t("Unmeasured", "未测量") : data.mode === "cold" ? t("Unmeasured. The target starts a new execution.", "未测量。目标节点将启动新的运行实例。") :
          t("Awaiting a measured source pause", "正在等待源节点暂停时间的测量结果"),
      }} />
      <details className="disclosure"><summary>{t("Technical details", "技术详情")}</summary>
        <Details value={{ source_worker: data.source_worker_id, target_worker: data.target_worker_id, capture_id: data.capture_id }} />
      </details>
      <MigrationMilestonesPanel data={data} />
      {data.precopy?.attempted && <MigrationPrecopyPanel precopy={data.precopy} />}
      {data.boot_environment && <Details value={{
        applied_target_boot_environment_revision: data.boot_environment.revision,
        target_boot_execution: data.boot_environment.execution,
      }} />}
      {data.cancel_requested && <p role="status">{t("Cancellation requested. Follow the journal for the source and target decisions.", "已请求取消。可在日志中查看源节点和目标节点的处理结果。")}</p>}
      {data.error && <div className="callout" role="alert">
        <strong>{data.error.code}</strong><span>{friendlyText(data.error.message)}</span>
        {data.error.reason_code && <span>{data.error.reason_code}</span>}
        {data.error.retry && <span>{t("Retry", "重试")}{" "}{label(data.error.retry)}</span>}
      </div>}
    </> : !error && <p role="status">{t("Loading the migration journal…", "正在加载迁移日志…")}</p>}
  </>
}
