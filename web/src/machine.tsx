import { useAdvancedMode } from "./advanced-mode"
import { Capabilities } from "./features/settings/Capabilities"
import { lazy, Suspense, useEffect, useRef, useState } from "react"
import type { Machine, MachineEgressAllowlist, MachineNetwork, MachineResourceStatus, Page, ResourcePatch, RunningLease, Service, Task } from "../../sdk/typescript/src/index"
import type { SnapshotRecord } from "../../sdk/typescript/src/snapshot-versions"
import { machine as machinePath, PlatformError, service, snapshot, task } from "../../sdk/typescript/src/index"
import { t } from "./i18n"
import type { Actions } from "./main"
import { MachineAccounts } from "./AgentAuthModal"
import { MachineAgentSessions } from "./AgentSessions"
import { AutomationsPage } from "./Automations"
import { api, bundleBound, Callout, Details, download, fullStateBlock, label, machinePowerState, machinePressureNotice, networkModes, num, Section, segment, State, str, time, useRemote } from "./common"
import { Archive, Bot, ListChecks, Layers3, Ellipsis, Globe2, Pencil, ChevronDown, LayoutDashboard, SquareTerminal, FolderOpen, Network, Camera, GitFork, Settings } from "lucide-react"
import styles from "./features/machine/detail.module.css"
import { MachineBackups, MachineStorage } from "./features/machine/MachineBackups"
import { MachineConsole } from "./features/machine/MachineConsole"
import { MachineMigration } from "./features/machine/MachineMigration"
import { MachineWebAddress, PreviewButton } from "./features/machine/MachineWebAddress"
import { ActivityTimeline, Lineage, OverviewLinks, SizePresets } from "./features/machine/OverviewSections"
import { ResourceUsage } from "./features/machine/ResourceUsage"
import { WorkspaceGuide } from "./features/machine/WorkspaceGuide"
import { Files } from "./features/files/FileBrowser"
import { fileDigest } from "./features/files/digest"
export { fileDigest } from "./features/files/digest"
import { Button } from "./daytona/button"
import { DropdownMenu, DropdownMenuTrigger, DropdownMenuItem, DropdownMenuContent } from "./daytona/dropdown-menu"
import { currentServiceObservation, fixtureScene, useCollection } from "./api"
import { machineHref, terminalHref } from "./routes"
import type { Field } from "./common"
import { policyFields, policyOverrides } from "./lifecycle-policy"
import { memoryForkProfileLabel } from "./memory-fork"
import { changePower, hasManagedSSH, hasVerifiedSSHHostKey, WorkspaceActions } from "./workspace-actions"
import { Branches } from "./branches"
import { SnapshotTransferStatus } from "./features/catalog/SnapshotTransferStatus"
import { MachineSpecPanel } from "./features/machine-spec/MachineSpecPanel"
import { friendlyText, hasOpaqueID, machineCLIArg } from "./display"
import { guestUser, guestWorkspace } from "./guest-workspace"
import { guestWorkspaceCommand } from "./interactive-shell"
import { operationTarget, rememberManagedSnapshot } from "./features/operations/OperationResults"
const Terminal = lazy(() => import("./Terminal"))
const Desktop = lazy(() => import("./Desktop"))

type Context = { machine: Machine; actions: Actions; revision: number }
const primaryTabs = [
  { id: "overview", icon: LayoutDashboard }, { id: "terminal", icon: SquareTerminal },
  { id: "networking", icon: Network }, { id: "checkpoints", icon: Camera }, { id: "backups", icon: Archive },
  { id: "forks", icon: GitFork }, { id: "automations", icon: ListChecks }, { id: "files", icon: FolderOpen },
  { id: "agents", icon: Bot }, { id: "settings", icon: Settings },
]
const secondaryTabs = ["console", "spec", "tasks", "migration"]
const tabLabel = (id: string) => id === "console" ? t("Console log", "控制台日志") : label(id)
const aliases: Record<string, string> = { services: "networking", snapshots: "checkpoints", branches: "forks", activity: "settings" }
const commandFields = () => [
  { name: "command", label: t("Command", "命令"), type: "textarea" as const, required: true },
  { name: "cwd", label: t("Guest working directory", "客户机工作目录"), value: guestWorkspace },
  { name: "user", label: t("Guest user", "客户机用户"), value: guestUser }
]
function command(form: FormData) {
  const argv = ["/bin/sh", "-c", str(form, "command")]
  const cwd = str(form, "cwd") || undefined
  const user = str(form, "user") || undefined
  return cwd === guestWorkspace && user === guestUser ? guestWorkspaceCommand(argv) : { argv, cwd, user }
}
const taskID = (value: Task) => value.task_id ?? value.id ?? ""

export function capabilityReason(machine: Machine | undefined, feature: string) {
  const capability = machine?.capabilities?.[feature]
  if (capability?.supported !== false) return undefined
  return friendlyText(capability.message ?? capability.reason_code) || t("This machine does not currently support the action.", "这台机器当前不支持此操作。")
}

function FeatureStatus({ reason }: { reason?: string }) {
  return reason ? <p className="feature-status" role="status">{reason}</p> : null
}

export function MachineView({ tab, detailId, openWeb, savedFiles, principal, ...context }: Context & {
  tab: string; detailId?: string; openWeb?: boolean; savedFiles?: boolean; principal?: string
}) {
  const { machine, actions } = context
  const base = machineHref(machine.machine_id)
  const legacyTask = tab === "automations" && detailId && !detailId.startsWith("job_")
  const current = legacyTask ? "tasks" : aliases[tab] ?? tab
  const selected = (primaryTabs.some(tab => tab.id === current) || secondaryTabs.includes(current) || current === "desktop") ? current : "overview"
  const secondaryActive = secondaryTabs.includes(selected)
  const guest = machine.health?.guest_management ?? machine.guest_management_status
  const resources = machine.resources ?? machine.spec?.resources
  const worker = machine.worker_id ?? machine.binding?.worker_id
  const pressure = machinePressureNotice(machine)
  return <article className={styles.detail} aria-label={machine.name}>
    <header className={styles.header}>
      <div className={styles.identity}>
        <div className={styles.headline}>
          <h1>{machine.name}</h1>
          <button type="button" className={styles.rename} aria-label={t("Rename machine", "重命名机器")} title={t("Rename machine", "重命名机器")} onClick={() => renameMachine(machine, actions)}><Pencil size={13} /></button>
          {machinePowerState(machine) !== "unknown" && <State value={machinePowerState(machine)} />}
          {worker && <span className={styles.host}>{worker === "local-worker" ? t("Local host") : hasOpaqueID(worker) ? t("Worker") : worker}</span>}
          {pressure && <span className={`state ${pressure.tone}`} title={friendlyText(pressure.detail)}><i aria-hidden="true" />{pressure.badge}</span>}
        </div>
        <div className={styles.machineMeta}>
          {resources?.cpu_count != null && <span>{resources.cpu_count} vCPU</span>}
          {resources?.memory_mib != null && <span>{resources.memory_mib / 1024} GiB</span>}
          {resources?.storage_gib != null && <span>{resources.storage_gib} GiB</span>}
          <Lineage machine={machine} revision={context.revision} />
          {machine.visibility && (principal && principal === machine.owner_principal_id
            ? <Button size="sm" variant="outline" onClick={() => {
              const share = machine.visibility === "private"
              actions.dialog({
                title: share ? t("Share machine", "共享机器") : t("Make machine private", "设为私有"),
                description: share ? t("Organization members can access this machine after its personal Agent logins are cleared.", "清除个人智能体登录后，组织成员可以访问这台机器。") : undefined,
                submit: share ? t("Share", "共享") : t("Make private", "设为私有"),
                act: () => actions.mutate("machines/" + segment(machine.machine_id) + "/visibility",
                  { visibility: share ? "shared" : "private" }, { method: "PATCH" }),
              })
            }}>{machine.visibility === "shared" ? t("Shared", "共享") : t("Private", "私有")}</Button>
            : <span>{machine.visibility === "shared" ? t("Shared", "共享") : t("Private", "私有")}</span>)}
          {guest && guest !== "unknown" && <span className={styles.guest}>{t("Guest", "客户机")}{" "}<State value={guest} /></span>}
        </div>
      </div>
      <WorkspaceActions key={machine.machine_id} machine={machine} actions={actions} surface="detail"
        capture={() => captureMachine(machine, actions, bundleBound(machine))}
        captureBlock={bundleBound(machine) ? checkpointBlocked(machine) :
          capabilityReason(machine, "clean_checkpoint") && capabilityReason(machine, "active_recovery")} />
    </header>
    {pressure && <div className="callout" role="status">
      <strong>{pressure.badge}</strong>
      <span>{friendlyText(pressure.detail)}</span>
      <Button size="sm" variant="outline" disabled={actions.powerPending.has(machine.machine_id)} onClick={() => changePower(machine, actions, pressure.action)}>
        {pressure.action === "wake" ? t("Wake machine", "唤醒机器") : t("Start machine", "启动机器")}
      </Button>
    </div>}
    <nav className={styles.tabs} aria-label={t("Machine sections", "机器详情导航")}>
      {primaryTabs.map(({ id, icon: Icon }) => <a aria-current={selected === id ? "page" : undefined} href={base + "/" + id}
        key={id} title={label(id)} aria-label={label(id)}><Icon size={16} aria-hidden="true"/><span>{label(id)}</span></a>)}
      <DropdownMenu modal={false}>
        <DropdownMenuTrigger className={styles.moreTab} data-active={secondaryActive || undefined}>
          {secondaryActive ? tabLabel(selected) : t("More", "更多")}<ChevronDown size={12} />
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end">
          {secondaryTabs.map(item => <DropdownMenuItem key={item} asChild>
            <a aria-current={selected === item ? "page" : undefined} href={base + "/" + item}>{tabLabel(item)}</a>
          </DropdownMenuItem>)}
        </DropdownMenuContent>
      </DropdownMenu>
    </nav>
    {machine.blocked_reasons?.length ? <div className="blockers">{machine.blocked_reasons.map(reason => <span key={reason}>{friendlyText(label(reason))}</span>)}</div> : null}
    <div className={styles.content} key={machine.machine_id}>
      {selected === "desktop" && (machine.desktop_profile === "software-vnc-v1" || machine.desktop_profile === "computer-use-v1") ? <Suspense fallback={<p role="status">{t("Loading desktop…", "正在加载桌面…")}</p>}><Desktop machine={machine} revision={context.revision} embedded /></Suspense>
        : selected === "terminal" ? <Execs {...context} initialExec={detailId} />
        : selected === "console" ? <MachineConsole machine={machine.machine_id} />
        : selected === "automations" ? <>
          <AutomationsPage actions={actions} machines={[machine]} machineId={machine.machine_id} revision={context.revision} selectedId={detailId} />
          <a href={machineHref(machine.machine_id, "tasks")}>{t("View persistent tasks", "查看持久任务")}</a>
        </>
        : selected === "tasks" ? <>
          <Tasks key={detailId ?? ""} {...context} initialTask={detailId} />
          <details className={styles.more}><summary>{t("Automatic machine lifecycle", "自动生命周期管理")}</summary><Activity {...context} policyOnly /></details>
        </>
        : selected === "files" ? <Files key={savedFiles ? "saved" : "default"} {...context} initialSaved={savedFiles} />
        : selected === "spec" ? <MachineSpecPanel {...context} />
        : selected === "networking" ? <Services {...context} openWeb={openWeb} />
        : selected === "forks" ? <Branches {...context} />
        : selected === "checkpoints" ? <><MachineCheckpoints {...context} /><Snapshots {...context} /></>
        : selected === "backups" && !fixtureScene ? <>
          <MachineBackups {...context} />
          <MachineStorage {...context} />
          <div className="actions">
            <a href={machineHref(machine.machine_id, "files") + "?view=saved"}>{t("Browse saved files", "浏览已保存的文件")}</a>
            <a href="#/backups">{t("Platform backup policies", "平台备份策略")}</a>
          </div>
        </>
        : selected === "backups" ? <Backups />
        : selected === "migration" ? <MachineMigration {...context} />
        : selected === "agents" ? <>
          <MachineAccounts key={machine.machine_id} machine={machine.machine_id} running={machinePowerState(machine) === "running"} />
          {!fixtureScene && <MachineAgentSessions machineId={machine.machine_id} revision={context.revision} />}
        </>
        : selected === "settings" ? <div className={styles.settings}><PowerSettings machine={machine} actions={actions} /><MachineConfiguration {...context} /><Activity {...context} /></div>
        : <Overview {...context} />}
    </div>
  </article>
}

function Backups() {
  return <>
    <div className={styles.backupBanner}><div><strong>{t("Platform backups", "平台备份")}</strong><p>{t("Backup policies and runs are managed by the platform administrator.", "备份策略和执行记录由平台管理员管理。")}</p></div>
      <a className={styles.primaryLink} href="#/backups">{t("View policies", "查看策略")}</a>
    </div>
    <WorkspaceGuide label={t("Backup policies", "备份策略")} title={t("Disaster recovery for your machines", "机器灾难恢复")}
      description={t("The administrator can run configured backup policies and review verified recovery artifacts.", "管理员可以执行已配置的备份策略，查看已验证的恢复文件。")}
      actions={<a className={styles.documentButton} href="#/backups">{t("View backup runs", "查看备份记录")}</a>}
      commands={[t("# Show local backup commands", "# 查看本地备份命令"), "pock admin backup --help"]} />
  </>
}

function renameMachine(machine: Machine, actions: Actions) {
  actions.dialog({
    title: t("Rename machine", "重命名机器"), submit: t("Rename", "重命名"),
    description: t("Changes the display name for this machine.", "更改这台机器的显示名称。"),
    fields: [{ name: "name", label: t("Machine name", "机器名称"), value: machine.name, required: true }],
    act: form => actions.mutate(machinePath(machine.machine_id), {
      name: str(form, "name"), expected_generation: machine.binding_generation,
    }, { method: "PATCH", revision: machine.revision }),
  })
}
function ManagedResources({ machine, actions, revision }: Context) {
  const advanced = useAdvancedMode()
  const path = machinePath(machine.machine_id)
  const result = useRemote<MachineResourceStatus>(path + "/resources", revision)
  const data = result.data
  const compute = data?.compute
  const seen = compute?.observed
  const caps = compute?.capabilities
  const fields: Field[] = []
  if (seen?.online_cpus != null && seen.cpus && (caps?.cpu_offline?.available_now || caps?.cpu_online?.available_now || caps?.cpu_grow?.available_now)) {
    fields.push({ name: "cpu_count", label: t("Online vCPUs", "在线 vCPU"), type: "number", value: seen.online_cpus,
      min: caps.cpu_offline?.available_now ? 1 : seen.online_cpus,
      max: caps.cpu_grow?.available_now ? seen.cpus.capacity : caps.cpu_online?.available_now ? seen.cpus.created : seen.online_cpus })
  }
  const ram = seen?.ram
  const memory = seen?.memory_mib ?? (ram ? ram.boot_mib + ram.plugged / 1048576 : undefined)
  if (ram && caps?.memory_grow?.available_now) {
    fields.push({ name: "memory_mib", label: t("Allocated memory (MiB)", "已分配内存（MiB）"), type: "number", value: memory, min: memory,
      max: ram.boot_mib + ram.capacity / 1048576, note: t("Increase in 128 MiB increments.", "以 128 MiB 为单位增加。") })
  }
  if (seen?.balloon && caps?.balloon?.available_now) {
    fields.push({ name: "balloon_target_mib", label: t("Balloon target (MiB)", "内存气球目标值（MiB）"), type: "number", value: seen.balloon.target_mib, min: 0 })
  }
  if (data?.cpu_limit) {
    fields.push({ name: "cpu_limit_millicpus", label: t("CPU bandwidth (millicpus)", "CPU 配额（毫核）"), type: "number",
      value: data.cpu_limit.requested_millicpus ?? "", min: 1, note: t("Clear the field to restore the allocated bandwidth.", "留空即可恢复已分配的 CPU 配额。") })
  }
  const edit = () => actions.dialog({ title: t("Adjust live resources", "调整运行资源"), submit: t("Apply", "应用"), fields, act: async form => {
    const patch: ResourcePatch = {}
    for (const field of fields) {
      const raw = str(form, field.name)
      if (raw === String(field.value ?? "")) continue
      if (field.name === "cpu_limit_millicpus" && raw === "") patch.cpu_limit_millicpus = null
      else {
        const value = Number(raw)
        if (!raw || !Number.isSafeInteger(value) || value < (field.min ?? 0)) throw new Error(t("Enter a valid integer for ", "请输入有效整数： ") + field.label)
        Object.assign(patch, { [field.name]: value })
      }
    }
    if (!Object.keys(patch).length) throw new Error(t("Choose a setting to change.", "请先修改至少一项设置。"))
    return actions.mutate(path, { resources: patch, expected_generation: machine.binding_generation }, { method: "PATCH", revision: machine.revision })
  } })
  const quota = data?.cpu_limit
  return <Section title={t("Live resources", "运行资源")} actions={fields.length > 0 && <button onClick={edit}>{t("Adjust", "调整")}</button>}>
    <Callout error={result.error}/>
    {!result.error && !seen && <p className={styles.note}>
      {data ? compute?.pending?.operation_id ? t("The resource change is pending.", "正在等待资源调整生效。") : t("Live allocation has not been observed.", "暂无实时资源分配数据。")
        : t("Reading live allocation…", "正在读取资源分配…")}
    </p>}
    {data && (seen || quota) && <Details value={{
      online_vCPUs: seen?.online_cpus, allocated_memory_MiB: memory,
      effective_millicpus: quota ? quota.quota_usec === null ? t("Unlimited", "不限") : quota.quota_usec * 1000 / quota.period_usec : undefined,
    }} />}
    {advanced && compute && <details className="disclosure"><summary>{t("Advanced runtime", "高级运行参数")}</summary>
      <Details value={{
        profile: compute.profile, allocated_vCPU_slots: seen?.cpus?.created,
        balloon_target_MiB: seen?.balloon?.target_mib, balloon_actual_MiB: seen?.balloon?.actual_mib,
        full_state_capture: compute.capture_compatible ? t("Compatible", "兼容") : t("Unavailable for this profile", "当前配置不支持"),
      }} />
      {compute.pending?.operation_id && <a href={"#/operations/" + segment(compute.pending.operation_id)}>{t("View pending operation", "查看待处理操作")}</a>}
    </details>}
  </Section>
}

function Overview({ machine, actions, revision }: Context) {
  const advanced = useAdvancedMode()
  return <>
    <ActivityTimeline machine={machine} revision={revision} />
    <ResourceUsage machine={machine} revision={revision} />
    <SizePresets machine={machine} actions={actions} />
    <OverviewLinks machine={machine} revision={revision} />
    {bundleBound(machine) && <ManagedResources machine={machine} actions={actions} revision={revision} />}
    <Section title={t("Health", "健康状况")}>
      <Details value={{
        VM: machinePowerState(machine) === "unknown" ? undefined : label(machinePowerState(machine)),
        guest_management: machine.health?.guest_management ?? machine.guest_management_status,
        workload: machine.health?.workload, workload_error: machine.health?.workload_error?.message,
        network_identity: machine.health?.network_identity, services: machine.health?.services,
        last_user_activity: machine.last_user_activity_at && time(machine.last_user_activity_at),
      }} />
      {advanced && machine.operation_id && <div className="panel-footer"><a href={"#/operations/" + segment(machine.operation_id)}>{t("View current operation", "查看当前操作")}</a></div>}
    </Section>
  </>
}

function PowerSettings({ machine, actions }: Pick<Context, "machine" | "actions">) {
  const power = machinePowerState(machine)
  const native = bundleBound(machine)
  const pending = actions.powerPending.has(machine.machine_id)
  const actionsForPower = power === "running" ? (native ? [
    { kind: "standby", title: t("Standby", "待机"), description: t("Suspend in memory and retain the current host allocation.", "暂停运行，保留内存及宿主机资源。"), reason: fullStateBlock(machine, "lifecycle.standby") },
    { kind: "hibernate", title: t("Hibernate", "休眠"), description: t("Save memory and guest state before releasing compute.", "保存内存和客户机状态后释放计算资源。"), reason: fullStateBlock(machine, "state.hibernate") },
    { kind: "stop", title: t("Cold stop", "冷关机"), description: t("End the current execution and retain the guest disk.", "结束当前运行，保留客户机磁盘。"), reason: fullStateBlock(machine, "lifecycle.stop") },
  ] : [
    { kind: "pause", title: t("Hibernate", "休眠"), description: t("Save the current execution for a later resume.", "保存当前状态，以便稍后恢复。"), reason: capabilityReason(machine, "pause") },
    { kind: "stop", title: t("Cold stop", "冷关机"), description: t("End the current execution and retain the guest disk.", "结束当前运行，保留客户机磁盘。"), reason: undefined },
  ]) : power === "stopped" ? [
    { kind: "start", title: t("Start", "启动"), description: t("Boot the machine from its guest disk.", "从客户机磁盘启动。"), reason: undefined },
  ] : power === "hibernated" || power === "standby" ? [
    { kind: power === "standby" ? "wake" : native ? "start" : "resume", title: t("Wake", "唤醒"), description: t("Resume the saved execution.", "从保存的状态恢复运行。"),
      reason: native && power === "standby" ? fullStateBlock(machine, "lifecycle.standby_wake") : undefined },
  ] : []
  return <section><h2 className={styles.sectionTitle}>{t("Power", "电源")}</h2>
    {actionsForPower.length ? <div className={styles.powerOptions}>{actionsForPower.map(item => <div className={styles.powerOption} key={item.kind}>
      <div><strong>{item.title}</strong><p>{item.reason ?? item.description}</p></div>
      <Button size="sm" variant="outline" disabled={pending || Boolean(item.reason)} onClick={() => changePower(machine, actions, item.kind)}>{item.title}</Button>
    </div>)}</div> : <p className={styles.note}>{t("Power actions will be available once the machine reports its state.", "等待机器上报状态后即可执行电源操作。")}</p>}
    <div className={styles.deleteRow}>
      <p>{t("Permanently remove this machine and its runtime binding.", "永久删除此机器及其运行时绑定。")}</p>
      <Button size="sm" variant="destructive" disabled={pending} onClick={() => changePower(machine, actions, "delete")}>{t("Delete machine", "删除机器")}</Button>
    </div>
  </section>
}

function MachineConfiguration({ machine, actions }: Context) {
  const advanced = useAdvancedMode()
  const resources = machine.resources ?? machine.spec?.resources
  return <>
    <section><h2 className={styles.sectionTitle}>{t("Name", "名称")}</h2><div className={styles.powerOption}>
      <div><strong>{t("Machine name", "机器名称")}</strong><p>{t("Change the display name used in the workspace. The machine ID stays the same.", "更改机器在工作区中的显示名称。")}</p></div>
      <Button size="sm" variant="outline" onClick={() => renameMachine(machine, actions)}>{t("Rename", "重命名")}</Button>
    </div></section>
    <details className={styles.more}><summary>{t("Machine configuration and capabilities", "机器配置与能力")}</summary>
    <Section title={t("Machine configuration", "机器配置")} actions={<button onClick={() => actions.dialog({
      title: t("Edit machine", "编辑机器"), submit: t("Save", "保存"),
      fields: bundleBound(machine) ? [{ name: "name", label: t("Name", "名称"), value: machine.name, required: true }] : [
        { name: "name", label: t("Name", "名称"), value: machine.name, required: true },
        { name: "cpu_count", label: "vCPUs", value: resources?.cpu_count, type: "number", min: 1 },
        { name: "memory_mib", label: t("Memory (MiB)", "内存（MiB）"), value: resources?.memory_mib, type: "number", min: 1 },
        { name: "storage_gib", label: t("Storage (GiB)", "存储（GiB）"), value: resources?.storage_gib, type: "number", min: 1 },
        { name: "overlay_gib", label: t("Overlay (GiB)", "可写层（GiB）"), value: resources?.overlay_gib, type: "number", min: 1 }
      ],
      act: form => {
        const fields = ["cpu_count", "memory_mib", "storage_gib", "overlay_gib"] as const
        const changed = fields.flatMap(key => {
          const value = num(form, key)
          return value && value !== resources?.[key] ? [[key, value]] : []
        })
        return actions.mutate(machinePath(machine.machine_id), {
          name: str(form, "name"), expected_generation: machine.binding_generation,
          ...(changed.length ? { resources: Object.fromEntries(changed) } : {})
        }, { method: "PATCH", revision: machine.revision })
      }
    })}>{t("Edit", "编辑")}</button>}>
      <Details value={{template:machine.template_id,boot_mode:machine.boot_mode,power_state:machinePowerState(machine),guest_management:machine.health?.guest_management ?? machine.guest_management_status,workload:machine.health?.workload,workload_error:machine.health?.workload_error?.message,network_identity:machine.health?.network_identity,services:machine.health?.services,desired_power:machine.desired_power,last_activity:time(machine.last_user_activity_at)}}/>
      <details className="disclosure"><summary>{t("Runtime binding and identity", "运行时绑定与标识")}</summary>      <Details value={{
        template: machine.template_id, desired_power: machine.desired_power,
        binding_generation: machine.binding_generation, revision: machine.revision,
        binding: machine.binding?.binding_id, runtime_name: machine.runtime_name, worker: machine.worker_id ?? machine.binding?.worker_id,
        owner_status: machine.owner_status, last_confirmed_power: machine.last_confirmed_power_state,
        runtime_instance: machine.binding?.runtime_instance_id, runtime_bundle: machine.binding?.runtime_bundle_id,
        incarnation: machine.binding?.incarnation_id, execution_epoch: machine.binding?.execution_epoch,
        runtime_identity: machine.binding?.runtime_identity ?? machine.runtime_identity,
        runtime_state_reason: machine.binding?.state_reason ?? machine.state_reason,
        ssh_host_key: machine.binding?.guest_management_evidence?.ssh_host_key,
        last_observed: time(machine.observed_at), last_activity: time(machine.last_user_activity_at),
        guest_management: machine.guest_management_status, vCPUs: resources?.cpu_count,
        memory_MiB: resources?.memory_mib, storage_GiB: resources?.storage_gib,
        overlay_GiB: resources?.overlay_gib,
        ...(machine.memory_fork_profile ? { [t("Configured RAM profile", "内存配置")]: memoryForkProfileLabel(machine.memory_fork_profile) } : {}),
      }} />
      </details>
      {advanced && machine.operation_id && <div className="panel-footer"><a href={"#/operations/" + segment(machine.operation_id)}>{t("View current operation", "查看当前操作")}</a></div>}
    </Section>
    <Capabilities values={machine.capabilities} />
    </details>
  </>
}

type Exec = { exec_id: string; state?: string; revision?: number; exit_code?: number | null; tty?: boolean
  source_device_id?: string; source_binding?: "bound" | "unbound" }
type ExecResult = Exec & { output?: { stream: string; data: string }[]; next?: number; gap?: unknown; error?: string }
function Execs({ machine, actions, revision, initialExec }: Context & { initialExec?: string }) {
  const path = machinePath(machine.machine_id) + "/execs"
  const sessions = useRemote<Page<Exec>>(path, revision)
  const [current, setCurrent] = useState(initialExec)
  useEffect(() => setCurrent(initialExec), [initialExec])
  const [removed, setRemoved] = useState<Set<string>>(new Set())
  const [pending, setPending] = useState("")
  const [removeError, setRemoveError] = useState<unknown>()
  const visible = sessions.data?.items.filter(exec => !removed.has(exec.exec_id)) ?? []
  async function remove(exec: Exec) {
    setPending(exec.exec_id)
    setRemoveError(undefined)
    try {
      await api.terminateExec(exec.exec_id)
      setRemoved(previous => new Set(previous).add(exec.exec_id))
      if (current === exec.exec_id) setCurrent(undefined)
      actions.refresh()
    } catch (error) { setRemoveError(error) } finally { setPending("") }
  }
  const [result, setResult] = useState<ExecResult>()
  const run = () => actions.dialog({
    title: t("Run command", "运行命令"), fields: [...commandFields(), { name: "wait_seconds", label: t("Wait (seconds)", "等待时长（秒）"), type: "number", value: 5, min: 0 }],
    act: async form => setResult(await actions.mutate<ExecResult>(machinePath(machine.machine_id) + "/exec", {
      ...command(form), wait_seconds: num(form, "wait_seconds")
    }, { revision: machine.revision }))
  })
  return <>
    <Section title={t("Native sessions", "终端会话")} actions={<><Button size="sm" variant="outline" onClick={run}>{t("Run command", "运行命令")}</Button><Button size="sm" asChild><a href={terminalHref(machine.machine_id)} target="_blank" rel="noopener noreferrer">{t("Open terminal", "打开终端")}</a></Button></>}>
      <Callout error={sessions.error} />
      <Callout error={removeError} />
      {visible.length === 0 ? <p className="empty">{sessions.error ? "" : sessions.data ? t("No sessions yet.", "暂无会话。") : t("Loading sessions…", "正在加载会话…")}</p> : <div className="rows">
        {visible.map((exec, index) => {
          const ended = ["lost", "session_lost", "failed", "exited", "terminated", "dismissed", "done", "closed"].includes((exec.state ?? "").toLowerCase())
          return <div className="row session-row" key={exec.exec_id}>
          <strong>{t("Session", "会话")} {index + 1}</strong><State value={exec.state} />{exec.exit_code != null && <span>{t(`Exit ${exec.exit_code}`, `退出码 ${exec.exit_code}`)}</span>}
          {exec.source_device_id && <span>{t("Paired device", "已配对设备")}</span>}
          <div className="actions session-actions">{!ended && <Button variant="outline" size="sm" asChild><a href={terminalHref(machine.machine_id, exec.exec_id)} target="_blank" rel="noopener noreferrer">{t("Attach", "连接")}</a></Button>}
          <Button variant={ended ? "outline" : "ghostDestructive"} size="sm" disabled={!!pending} onClick={() => void remove(exec)}>
            {pending === exec.exec_id ? t("Removing…") : ended ? t("Dismiss", "清除") : t("Terminate", "终止")}</Button></div>
        </div>})}
      </div>}
    </Section>
    {current && <Section title={t("Terminal", "终端")} actions={<button onClick={() => {
      setCurrent(undefined)
      location.hash = machineHref(machine.machine_id, "terminal")
    }}>{t("Disconnect", "断开连接")}</button>}><Suspense fallback={<p className="empty">{t("Loading terminal…", "正在加载终端…")}</p>}><Terminal key={current} execId={current} machine={machine} actions={actions} embedded /></Suspense></Section>}
    {result && <Section title={t("Command response", "命令结果")}>
      <Details value={{ state: result.state, exit_code: result.exit_code, output_cursor: result.next, output_gap: result.gap, error: result.error }} />
      <pre className="record">{result.output?.map(entry => {
        const bytes = Uint8Array.from(atob(entry.data), char => char.charCodeAt(0))
        return new TextDecoder().decode(bytes)
      }).join("")}</pre>
    </Section>}
  </>
}

export function Tasks({ machine, actions, revision, initialTask }: Context & {initialTask?: string}) {
  const path = machinePath(machine.machine_id) + "/tasks"
  const blocked = capabilityReason(machine, "persistent_task")
  const history = useCollection<Task>(path, revision)
  const [selected, setSelected] = useState<string>(initialTask ?? "")
  const [stream, setStream] = useState("stdout")
  const detail = useRemote<Task>(selected ? task(selected) : "", revision)
  const start = <button className="primary" disabled={Boolean(blocked)} title={blocked} onClick={() => actions.dialog({
      title: t("Start task", "启动任务"), fields: [...commandFields(), { name: "task_key", label: t("Task key (optional)", "任务键（可选）") }],
      act: form => actions.mutate(path, { ...command(form), expected_generation: machine.binding_generation, ...(str(form, "task_key") ? { task_key: str(form, "task_key") } : {}) }, { revision: machine.revision })
    })}>{t("Start task", "启动任务")}</button>
  const empty = history.items && !history.items.length && (!machine.task_metadata_status || machine.task_metadata_status === "complete")
  return <>
    {empty && <WorkspaceGuide label={t("Persistent tasks", "持久任务")} title={fixtureScene ? t("Automate work on this machine", "在此机器上自动执行任务") : t("Run a persistent task", "运行持久任务")}
      description={t("Run a command inside this machine and follow its state and output here.", "在机器中运行命令，在此查看状态和输出。")} actions={start} />}
    {!empty && <Section title={t("Persistent tasks", "持久任务")} actions={start}>
      <FeatureStatus reason={blocked} />
      {machine.task_metadata_status === "unavailable" && <p className="empty">{t("The Guest task index is unavailable.", "暂时无法读取客户机任务索引。")}</p>}
      {machine.task_metadata_status === "stale" && <p className="empty">{t("Showing the last recorded task index.", "当前显示上次记录的任务索引。")}</p>}
      <Callout error={history.error} />
      {history.items?.length ? <div className="rows">{history.items.map((item, index) => <div className="row" key={taskID(item)}>
        <button className="text-button" onClick={() => setSelected(taskID(item))}>{t("Task", "任务")} {index + 1}</button>
        <State value={item.state} /><span>{item.exit_code == null ? "" : t(`Exit ${item.exit_code}`, `退出码 ${item.exit_code}`)}</span><span className="muted">{time(item.observed_at)}</span>
        {["accepted", "starting", "running", "cancelling"].includes(item.state) && <button onClick={() => actions.dialog({
          title: t("Cancel task", "取消任务"), destructive: true, fields: [{ name: "grace_seconds", label: t("Grace period (seconds)", "宽限时间（秒）"), type: "number", min: 0, value: 5 }],
          act: form => actions.mutate(task(taskID(item)) + "/cancel", { grace_seconds: num(form, "grace_seconds") }, { revision: machine.revision })
        })}>{t("Cancel", "取消")}</button>}
      </div>)}</div> : <p className="empty">{history.error ? "" : !history.items ? t("Loading tasks…", "正在加载任务…") : ""}</p>}
    </Section>}
    {selected && <Section title={t("Task output", "任务输出")} actions={<select aria-label={t("Output stream", "输出流")} value={stream} onChange={event => setStream(event.target.value)}>
      <option value="stdout">stdout</option><option value="stderr">stderr</option>
    </select>}><Callout error={detail.error} />
      {detail.data && <Details value={{ state: detail.data.state, exit_code: detail.data.exit_code, observed: time(detail.data.observed_at) }} />}
      <TaskOutput key={selected + stream} id={selected} stream={stream} />
    </Section>}
  </>
}

function TaskOutput({ id, stream }: { id: string; stream: string }) {
  const offset = useRef(0)
  const decoder = useRef(new TextDecoder())
  const [output, setOutput] = useState("")
  const [error, setError] = useState<unknown>()
  const [reconnect, setReconnect] = useState(0)
  const [ended, setEnded] = useState(false)
  useEffect(() => {
    const abort = new AbortController()
    setError(undefined)
    setEnded(false)
    const read = async () => {
      try {
        for await (const chunk of api.taskOutput(id, stream, offset.current, abort.signal)) {
          offset.current = chunk.next
          const reset = chunk.gap ? decoder.current.decode() + `\n[Output gap before byte ${chunk.start}]\n` : ""
          const text = decoder.current.decode(chunk.bytes, { stream: true })
          setOutput(previous => (previous + reset + text).slice(-150000))
        }
        const trailing = decoder.current.decode()
        setOutput(previous => previous + trailing)
        setEnded(true)
      } catch (error) {
        if (!abort.signal.aborted) setError(error)
      }
    }
    void read()
    return () => abort.abort()
  }, [id, stream, reconnect])
  return <div className="task-log"><div className="log-meta"><span>{ended ? t("Complete", "完成") : error ? t("Disconnected", "已断开") : t("Following", "正在跟踪")}{" "}{t("· Byte", "· 字节偏移")}{" "}{offset.current}</span>{error ? <button onClick={() => setReconnect(value => value + 1)}>{t("Reconnect", "重新连接")}</button> : null}</div>
    <Callout error={error} /><pre>{output}</pre></div>
}

function readiness(service?: Service) {
  return typeof service?.readiness === "object" && service.readiness
    ? service.readiness as { type?: string; path?: string; expected_status?: number }
    : undefined
}

export function ServiceStatus({ item, machine }: { item: Service; machine?: Machine }) {
  const advanced = useAdvancedMode()
  const observation = currentServiceObservation(item, machine)
  if (item.enabled === false) return <State value="disabled" />
  if (!observation) return <State value="unknown" />
  return <div className={styles.observation}>
    <State value={observation.status} />
    <span>{label(observation.scope)} · {label(observation.stage)}</span>
    {observation.observed_at && <time dateTime={observation.observed_at}>{time(observation.observed_at)}</time>}
    {observation.reason_code && <span title={observation.reason_code}>{label(observation.reason_code.toLowerCase())}</span>}
    {advanced && observation.operation_id && <a href={"#/operations/" + segment(observation.operation_id)}>{t("View operation", "查看操作")}</a>}
  </div>
}

export function Services({ machine, actions, revision, openWeb }: Context & { openWeb?: boolean }) {
  const path = machinePath(machine.machine_id) + "/services"
  const list = useCollection<Service>(path, revision)
  const network = useRemote<MachineNetwork>(machine.network ? machinePath(machine.machine_id) + "/network" : "", revision)
  const egressPath = machinePath(machine.machine_id) + "/egress-allowlist"
  const egress = useRemote<MachineEgressAllowlist>(fixtureScene ? "" : egressPath, revision)
  const [error, setError] = useState<unknown>()
  const configure = (current?: Service, defaultProtocol: Service["protocol"] = "http") => actions.dialog({
    title: current ? t("Edit service", "编辑服务") : t("Create service", "创建服务"), submit: current ? t("Save", "保存") : t("Create", "创建"),
    fields: [
      { name: "name", label: t("Name", "名称"), value: current?.name, required: true },
      ...(current ? [{
        name: "protocol", label: t("Protocol", "协议"), value: current.protocol,
        options: [{ value: current.protocol }],
        note: t("Protocol is immutable; create a new service to use a different protocol.", "协议不可更改；如需更换协议，请新建服务。"),
      }] : [{
        name: "protocol", label: t("Protocol", "协议"), value: defaultProtocol,
        options: ["http", "https", "ssh", "tcp-mtls", ...(machine.boot_mode === "system" ? ["vnc"] : [])].map(value => ({ value })),
      }]),
      { name: "guest_port", label: t("Guest port", "客户机端口"), type: "number", value: current?.guest_port ?? (defaultProtocol === "ssh" ? 22 : 8080), min: 1, required: true },
      { name: "readiness", label: t("Readiness probe", "就绪探测"), value: readiness(current)?.type ?? "tcp", options: [{ value: "tcp", label: t("TCP connection", "TCP 连接") }, { value: "http", label: t("HTTP response", "HTTP 响应") }] },
      { name: "health_path", label: t("HTTP health path", "HTTP 健康检查路径"), value: readiness(current)?.path ?? "/" },
      { name: "health_status", label: t("Expected HTTP status", "预期 HTTP 状态码"), type: "number", min: 100, value: readiness(current)?.expected_status ?? 200 }
    ],
    act: form => actions.mutate(current ? service(current.service_id) : path, {
      name: str(form, "name"), ...(current ? {} : { protocol: str(form, "protocol") }), guest_port: num(form, "guest_port"),
      ...(current ? {} : { expected_generation: machine.binding_generation }),
      readiness: str(form, "readiness") === "http"
        ? { type: "http", path: str(form, "health_path"), expected_status: num(form, "health_status") }
        : { type: "tcp" }
    }, { method: current ? "PATCH" : "POST", revision: current?.revision ?? machine.revision })
  })
  const ssh = list.items?.find(item => item.protocol === "ssh" && item.enabled !== false)
  const hosts = list.items?.filter(item => item.public_host && item.enabled !== false)
  const accessMode = networkModes.find(mode => mode.value === machine.network?.mode)?.label
  return <>
    <section className={styles.networkGroup}>
      <h2 className={styles.sectionTitle}>{t("Networks", "网络")}</h2>
      <Callout error={network.error} />
      {machine.network ? <>
        <p>{accessMode ? t(accessMode) : t("Private network", "私有网络")}</p>
        <p>{network.data?.private_ipv4 || network.data?.guest_ipv4
          ? <>{t("Address", "地址")}{" "}<code>{network.data.private_ipv4 ?? network.data.guest_ipv4}</code>{network.data.dns_name && !hasOpaqueID(network.data.dns_name) && <> · <code>{network.data.dns_name}</code></>}</>
          : network.data?.state ? label(network.data.state) : t("Private address has not been reported.", "尚未上报私有地址。")}</p>
      </> : <>
        <p>{t("No private network is attached to this machine.", "此机器未连接私有网络。")}</p>
        <p>{t("Published services are listed under Ports.", "已发布的服务列在「端口」中。")}</p>
      </>}
    </section>
    {!fixtureScene && (egress.data || egress.error) && <section className={styles.networkGroup}>
      <header>
        <h2 className={styles.sectionTitle}>{t("Egress allowlist", "出网白名单")}</h2>
        {egress.data?.available && <button type="button" onClick={() => {
          const current = egress.data
          if (!current?.available) return
          actions.dialog({
            title: t("Edit egress allowlist", "编辑出网白名单"),
            submit: t("Save", "保存"),
            fields: [{
              name: "entries", type: "textarea", label: t("Allowed destinations", "允许的目标"),
              value: current.entries.join("\n"),
              note: t("Enter a hostname, wildcard, public IPv4 address or CIDR per line. Use none to block public egress, or leave blank to clear the allowlist.",
                "每行填一个域名、通配域名、公共 IPv4 地址或网段。填 none 禁止普通公网出站，留空清除白名单。"),
            }],
            act: form => actions.mutate(egressPath, {
              entries: str(form, "entries").split(/[\s,]+/).filter(Boolean),
            }, { method: "PUT", revision: current.revision }),
          })
        }}>{t("Edit", "编辑")}</button>}
      </header>
      <Callout error={egress.error} />
      {egress.data?.available && <p>{egress.data.entries.length > 0 ? egress.data.entries.join(", ") : t("Allow all", "允许全部")}</p>}
      {egress.data?.available === false && <p>{t("This machine runtime does not provide an egress allowlist.", "此机器的运行时没有可用的出网白名单。")}</p>}
    </section>}
    <section className={styles.networkGroup}>
      <header><h2 className={styles.sectionTitle}>SSH</h2>
        {list.items && <button type="button" onClick={() => configure(ssh, "ssh")}>{ssh ? t("Edit", "编辑") : t("Add SSH service", "添加 SSH 服务")}</button>}
      </header>
      <p>{ssh ? <>{t("The published SSH service forwards to Guest port", "SSH 服务转发到客户机端口")}{" "}<code>{ssh.guest_port}</code>.</>
        : list.items ? t("No SSH service is published for this machine.", "此机器尚未发布 SSH 服务。") : t("Published SSH service information is unavailable.", "暂时无法读取 SSH 服务信息。")}</p>
      {hasManagedSSH(machine) ? <p>{t("Connect through the Guest Agent with", "通过客户机代理连接：")}{" "}<code>pock ssh {machineCLIArg(machine.name, true)}</code>.</p>
        : ssh && <p>{t("Connect using your enrolled Guest SSH key.", "使用已登记的客户机 SSH 密钥连接。")}</p>}
    </section>
    <MachineWebAddress machine={machine} services={list.items} openWeb={openWeb} servicesError={list.error} actions={actions} revision={revision} />
    {fixtureScene && <section className={styles.networkGroup}>
      <header><h2 className={styles.sectionTitle}>{t("Custom domains", "自定义域名")}</h2><a href="#/domains">{t("View service domains →", "查看服务域名 →")}</a></header>
      <p>{hosts?.length ? t("Platform-managed hostnames are listed under Ports.", "平台管理的主机名列在「端口」中。") :
        list.items ? t("No public service hostnames are assigned.", "尚未分配公共服务主机名。") : t("Service hostnames are unavailable.", "暂时无法读取服务主机名。")}</p>
    </section>}
    <section className={styles.networkGroup}><h2 className={styles.sectionTitle}>{t("Ports", "端口")}</h2>
    <Callout error={list.error} /><Callout error={error} />
    {!list.items?.length && !list.error && <p className={styles.note} role="status">{list.items ? t("No services published.", "暂无已发布的服务。") : t("Loading services…", "正在加载服务…")}</p>}
    <div className="rows">{list.items?.map(item => {
      const ssh = item.protocol === "ssh"
      const http = item.protocol === "http" || item.protocol === "https"
      const url = item.public_host && http ? `https://${item.public_host}${item.public_port ? ":" + item.public_port : ""}` : undefined
      const connect = ssh ? `pock ${item.enabled !== false && hasVerifiedSSHHostKey(machine) ? "ssh --legacy" : "ssh-config"} ${machineCLIArg(machine.name, item.enabled !== false && hasVerifiedSSHHostKey(machine))}` : url
        ? `curl -H "Authorization: Bearer \$SANDBOX_TOKEN" "${url}"`
        : `pock port-forward ${item.service_id} --local-port 8080`
      return <div className={styles.port} key={item.service_id}>
        <span className={styles.portIcon}><Globe2 size={16} /></span>
        <div className={styles.portInfo}><div><strong>{item.public_host && !hasOpaqueID(item.public_host) ? item.public_host : item.name}</strong><code className="state">{item.protocol}</code></div>
          <p>{item.name}{" "}{t("· Forwards to guest port", "· 转发到客户机端口")}{" "}{item.guest_port}</p>
          <ServiceStatus item={item} machine={machine} />
        </div>
        <div className={styles.portActions}>
          {url && <PreviewButton item={item} />}
          <Button size="sm" variant="outline" onClick={() => configure(item)}>{t("Edit", "编辑")}</Button>
          <DropdownMenu><DropdownMenuTrigger asChild><Button variant="ghost" size="icon-sm" aria-label={t("Actions for ", "操作： ") + item.name}><Ellipsis /></Button></DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuItem onSelect={() => navigator.clipboard.writeText(connect).catch(setError)}>{t("Copy connection command", "复制连接命令")}</DropdownMenuItem>
              <DropdownMenuItem onSelect={() => actions.dialog({ title: t("Delete service", "删除服务"), destructive: true,
                act: () => actions.mutate(service(item.service_id), {}, { method: "DELETE", revision: item.revision }),
              })}>{t("Delete", "删除")}</DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
        <details className={styles.portDetails}><summary>{t("Configuration", "配置")}</summary>
          <Details value={{ host: item.public_host, public_port: item.public_port, readiness_probe: item.readiness,
            auth: item.auth, ssh_fingerprint: item.ssh_fingerprint, ssh_host_key: item.ssh_host_key, connection: connect }} />
        </details>
      </div>
    })}</div>
    <button type="button" className={styles.addPort} onClick={() => configure()}>{t("+ Add port", "+ 添加端口")}</button>
    </section>
  </>
}

function checkpointBlocked(machine: Machine) {
  const power = machinePowerState(machine)
  return fullStateBlock(machine, "state.checkpoint") ??
    (power === "running" || power === "standby" ? undefined : t("Start this machine before capturing its execution.", "请先启动机器，再保存当前运行状态。"))
}

function MachineCheckpoints({ machine, actions, revision }: Context) {
  const path = machinePath(machine.machine_id) + "/checkpoints"
  const { items, error } = useCollection<SnapshotRecord>(path, revision)
  const block = checkpointBlocked(machine)
  const create = () => actions.dialog({
    title: t("Save machine checkpoint", "保存原机检查点"), submit: t("Save", "保存"),
    fields: [{ name: "label", label: t("Label", "标签") }],
    act: form => actions.mutate(path, { label: str(form, "label"), expected_generation: machine.binding_generation }, { revision: machine.revision }),
  })
  function change(item: SnapshotRecord, rollback: boolean) {
    const target = path + "/" + segment(item.snapshot_id)
    actions.dialog({
      title: rollback ? t("Roll back to checkpoint", "回滚到检查点") : t("Delete checkpoint", "删除检查点"),
      submit: rollback ? t("Rollback", "回滚") : t("Delete", "删除"),
      description: rollback ? t("Replace this machine’s current execution with the saved state.", "用保存的状态替换这台机器的当前运行状态。")
        : t("Permanently delete this checkpoint. It can no longer be used to roll back this machine.", "永久删除此检查点，之后无法用它回滚这台机器。"),
      destructive: true, fields: [],
      act: () => rollback
        ? actions.mutate(target + "/rollback", { expected_generation: machine.binding_generation }, { revision: machine.revision })
        : actions.mutate(target, {}, { method: "DELETE", revision: item.revision }),
    })
  }
  return <Section title={t("Machine checkpoints", "原机检查点")} actions={<Button size="sm" disabled={Boolean(block) || Boolean(machine.operation_id)}
    title={block} onClick={create}>{t("Save checkpoint", "保存检查点")}</Button>}>
    <p className="subtle">{t("Use these checkpoints to roll back this machine, not to create another machine.", "原机检查点只用于回滚这台机器，不能用来创建其他机器。")}</p>
    <FeatureStatus reason={block} /><Callout error={error} />
    {!items?.length && !error && <p className="empty" role="status">{items ? t("No machine checkpoints yet", "暂无原机检查点") : t("Loading checkpoints…", "正在加载检查点…")}</p>}
    {!!items?.length && <div className="rows">{items.map(item => <div className="row snapshot-row" key={item.snapshot_id}>
      <div><strong>{friendlyText(item.label) || t("Checkpoint", "检查点")}</strong><small>{time(item.created_at)}</small></div>
      <State value={item.state} />
      <div className="actions">
        <Button size="sm" variant="outline" disabled={item.state !== "ready" || Boolean(machine.operation_id) || Boolean(block)} title={block} onClick={() => change(item, true)}>{t("Rollback", "回滚")}</Button>
        <Button size="sm" variant="outline" disabled={item.state !== "ready"} onClick={() => change(item, false)}>{t("Delete", "删除")}</Button>
      </div>
    </div>)}</div>}
  </Section>
}

function captureMachine(machine: Machine, actions: Actions, vm: boolean) {
  const clean = capabilityReason(machine, "clean_checkpoint")
  const recovery = capabilityReason(machine, "active_recovery")
  const managedAvailable = !fixtureScene && vm && machinePowerState(machine) === "running"
  actions.dialog({
    title: vm ? t("Capture VM snapshot", "创建虚拟机快照") : t("Capture snapshot", "创建快照"), submit: t("Capture", "保存"),
    fields: [{ name: "label", label: t("Label", "标签") }, ...(managedAvailable ? [{
      name: "managed_automations", label: t("Restore Automation jobs paused", "恢复时暂停自动化任务"), type: "checkbox" as const,
    }] : []), ...(!vm ? [{
      name: "purpose", label: t("Purpose", "用途"), value: clean ? "recovery" : "clone", options: [
        { value: "clone", label: t("Clean clone", "干净克隆"), disabled: Boolean(clean) },
        { value: "recovery", label: t("Recovery", "状态恢复"), disabled: Boolean(recovery) },
      ],
    }] : [])],
    act: async form => {
      const managed = managedAvailable && form.has("managed_automations")
      const operation = await actions.mutate(machinePath(machine.machine_id) + "/snapshots", {
        label: str(form, "label"), expected_generation: machine.binding_generation,
        ...(vm ? { capture_mode: "vm", ...(managedAvailable ? { managed_automations: Boolean(managed) } : {}) } : { purpose: str(form, "purpose") }),
      }, { revision: machine.revision })
      return managed ? rememberManagedSnapshot(operation) : operation
    },
  })
}

export function Snapshots({ machine, machines, actions, revision, directory = false, items }: {
  machine?: Machine; machines?: Machine[]; actions: Actions; revision: number; directory?: boolean; items?: SnapshotRecord[]
}) {
  const base = machine ? machinePath(machine.machine_id) : ""
  const history = useCollection<SnapshotRecord>(items ? "" : base ? base + "/snapshots" : "snapshots", revision)
  const captures = items ?? history.items
  const cleanBlock = capabilityReason(machine, "clean_checkpoint")
  const recoveryBlock = capabilityReason(machine, "active_recovery")
  const vmBlock = machine && checkpointBlocked(machine)
  const [error, setError] = useState<unknown>()
  const [transfers, setTransfers] = useState<Record<string, string>>({})
  const restoreFields = (vm: boolean): Field[] => [
    { name: "name", label: t("New machine name", "新机器名称"), required: true },
    ...(vm ? [{ name: "isolated", label: t("Isolate the new machine", "隔离新机器"), type: "checkbox" as const }] : []),
    { name: "spec", label: t("Spec overrides (JSON)", "覆盖 Spec（JSON）"), type: "textarea",
      note: vm ? t("Use version 1 with labels, environment variables or private networks.", "使用第 1 版 Spec 填写标签、环境变量或私有网络。")
        : t("Use version 1 with labels or environment variables.", "使用第 1 版 Spec 填写标签或环境变量。") },
  ]
  const restore = async (item: SnapshotRecord, form: FormData, body: Record<string, unknown>) => {
    const input = str(form, "spec").trim()
    let spec: unknown
    if (input) {
      try {
        spec = JSON.parse(input)
      } catch {
        throw new Error(t("Enter a JSON object for the Spec overrides.", "请用 JSON 对象填写要覆盖的 Spec。"))
      }
      if (!spec || typeof spec !== "object" || Array.isArray(spec)) {
        throw new Error(t("Enter a JSON object for the Spec overrides.", "请用 JSON 对象填写要覆盖的 Spec。"))
      }
    }
    try {
      return await actions.mutate("restores", { ...body, name: str(form, "name"),
        ...(form.has("isolated") ? { isolated: true } : {}), ...(spec ? { spec } : {}) })
    } catch (err) {
      if (err instanceof PlatformError && err.code === "SNAPSHOT_RETRIEVING" && err.operationId) {
        const operationID = err.operationId
        setTransfers(current => ({ ...current, [item.snapshot_id]: operationID }))
      }
      throw err
    }
  }
  const snapshotAction = (mode: string) => t(mode, ({
    Archive: "归档", Unarchive: "取消归档", Delete: "删除", Export: "导出", Verify: "验证", "Set current": "设为当前版本", Rollback: "回滚",
  } as Record<string, string>)[mode])
  const modal = (mode: string, item: SnapshotRecord) => {
    const resource = snapshot(item.snapshot_id)
    const vm = (item.capture_mode ?? item.capture_summary?.capture_mode) === "vm"
    if (mode === "Export") {
      api.response(resource + "/export").then(response => download(response, item.snapshot_id + ".tar")).catch(setError)
      return
    }
    if (mode === "Archive" || mode === "Unarchive") {
      actions.dialog({
        title: t(mode + " snapshot", snapshotAction(mode) + "快照"),
        fields: [],
        act: async () => {
          const op = await actions.mutate(resource + "/" + mode.toLowerCase(), {}, { revision: item.revision })
          setTransfers(current => ({ ...current, [item.snapshot_id]: op.operation_id }))
          return op
        },
      })
      return
    }
    if (mode === "Set current" && item.snapshot_version) {
      const version = item.snapshot_version
      actions.dialog({
        title: t("Set current snapshot version", "设为当前快照版本"),
        description: t(`New restores of ${version.name} will use ${version.version}.`, `之后从 ${version.name} 恢复时将使用版本 ${version.version}。`),
        fields: [],
        act: () => actions.mutate(`snapshot-names/${segment(version.name)}/current`,
          { snapshot_version: version.version }, { revision: version.alias_revision }),
      })
      return
    }
    if (vm && (mode === "Restore" || (mode === "Rollback" && machine))) {
      const policies = item.capture_summary?.restore_policies ?? ["exact", "clone_conflicts"]
      const preferred = policies.includes("clone_conflicts") ? "clone_conflicts" : policies[0]
      actions.dialog({
        title: mode === "Rollback" ? t("Rollback machine in place", "原地回滚机器") : t("New machine from snapshot", "从快照创建机器"),
        submit: mode === "Rollback" ? t("Rollback", "回滚") : t("Create machine", "创建机器"),
        destructive: mode === "Rollback",
        description: mode === "Rollback" ? t("Rewind this machine in place. The Worker automatically preserves a rescue StatePoint before replacing the current execution.", "将机器恢复到此快照。替换当前运行状态前，工作节点会自动保存应急恢复点。")
          : item.managed_automations ? t(`Create a new machine with ${item.captured_automations} paused Automation jobs. Restart a job to run it on the new machine.`, `新机器将包含 ${item.captured_automations} 个已暂停的自动化任务，可按需重新启动。`)
          : t("Launch an independent new machine from this saved snapshot.", "从此快照启动一台独立的新机器。"),
        fields: [
          ...(mode === "Restore" ? restoreFields(true) : []),
          ...(policies.length ? [{ name: "volume_policy", label: t("Volume restore policy", "数据卷恢复策略"), value: preferred, options: policies.map(value => ({
            value, label: value === "clone_conflicts" ? t("Create independent writable volumes", "创建独立的可写数据卷") : t("Require exact volume generations", "仅使用完全匹配的数据卷版本"),
          })) }] : []),
        ],
        act: form => {
          const body = preferred ? { volume_restore_policy: str(form, "volume_policy") } : {}
          if (mode === "Rollback" && machine) return actions.mutate(base + "/rollback",
            { snapshot_id: item.snapshot_id, ...body, expected_generation: machine.binding_generation }, { revision: machine.revision })
          const version = item.snapshot_version
          const reference = item.managed_automations && version
            ? { from_snapshot: version.name + "@" + version.version }
            : { snapshot_id: item.snapshot_id }
          return restore(item, form, { ...reference, ...body,
            ...(item.managed_automations ? { managed_automations: true } : {}) })
        },
      })
      return
    }
    actions.dialog({
      title: mode === "Restore" ? t("New machine from snapshot", "从快照创建机器") : mode === "Rollback" ? t("Rollback machine in place", "原地回滚机器") : t(mode + " snapshot", snapshotAction(mode) + "快照"),
      submit: mode === "Restore" ? t("Create machine", "创建机器") : snapshotAction(mode),
      destructive: ["Delete", "Rollback"].includes(mode),
      description: mode === "Rollback" ? t("Rewind this machine in place. A paused source is exported and retained as a rescue artifact.", "将机器恢复到此快照。已暂停的源机器将导出为应急恢复副本。")
        : mode === "Delete" ? t("Permanently delete this snapshot. You will no longer be able to restore from it.", "永久删除此快照。删除后，将无法再从此快照恢复。")
        : mode === "Restore" ? t("Launch a new independent machine from this snapshot.", "从此快照启动一台独立的新机器。") : undefined,
      fields: mode === "Rollback" ? [{ name: "task_disposition", label: t("Captured tasks", "已保存的任务"), options: [
        { value: "cancel_captured", label: t("Cancel captured tasks", "取消已保存的任务") }, { value: "resume_captured", label: t("Resume eligible captured tasks", "恢复符合条件的任务") }
      ] }] : mode === "Restore" ? restoreFields(false)
        : mode === "Verify" ? [{ name: "verification", label: t("Verification", "验证"), options: [{ value: "checksum" }, { value: "restore" }] }] : [],
      act: form => {
        if (mode === "Rollback" && machine) return actions.mutate(base + "/rollback", {
          snapshot_id: item.snapshot_id, expected_generation: machine.binding_generation,
          old_state_policy: "export_then_delete_on_paused", task_disposition: str(form, "task_disposition")
        }, { revision: machine.revision })
        if (mode === "Restore") return restore(item, form, { snapshot_id: item.snapshot_id })
        if (mode === "Verify") return actions.mutate(resource + "/verify", { verification: str(form, "verification") }, { revision: item.revision })
        return actions.mutate(resource, {}, { method: "DELETE", revision: item.revision })
      }
    })
  }
  const rows = <div className="rows">{captures?.map(item => {
    const version = item.snapshot_version
    const snapshotName = friendlyText(version?.name || item.label) || t("Checkpoint", "检查点")
    const remote = item.residency === "remote"
    const ready = item.state === "ready"
    const managedVerified = !item.managed_automations || typeof item.captured_automations === "number"
    const vm = (item.capture_mode ?? item.capture_summary?.capture_mode) === "vm"
    const transfer = transfers[item.snapshot_id] ?? item.transfer_attempt_id
    const choices = remote ? [] : vm ? (machine && !item.managed_automations ? ["Rollback"] : []) : ["Export", "Verify", ...(machine ? ["Rollback"] : [])]
    if (!version?.current && (!vm || ready)) choices.push("Delete")
    if (ready && item.residency) choices.push(remote || item.residency === "both" ? "Unarchive" : "Archive")
    if (ready && item.residency === "both") choices.push("Archive")
    if (ready && !remote && version && !version.current) choices.push("Set current")
    return <div key={item.snapshot_id}>
      <div className="row snapshot-row"><span className="machine-icon"><Layers3 size={17}/></span>
        <div><strong>{snapshotName}</strong>
          <small>{version ? `${version.version} · ${version.current ? t("Current", "当前") : label(version.publication)} · ` : ""}{time(item.created_at)}</small></div>
        <State value={remote ? "archived" : item.state}/>
        <span className="subtle">{vm ? t("VM checkpoint", "虚拟机检查点") : (item.purpose === "clone" ? t("Clean checkpoint", "干净检查点") : t("Recovery checkpoint", "恢复检查点")) + " · " + item.task_content}
          {item.managed_automations && <small>{t("Managed Automation ·", "托管自动化 ·")}{" "}{managedVerified ? t(`${item.captured_automations} saved jobs`, `${item.captured_automations} 个已保存任务`) : t("Saved job count unavailable", "暂无已保存任务数量")}</small>}</span>
        {!machine && item.source_machine_id && <a href={"#/machines/"+segment(item.source_machine_id)+"/snapshots"}>{operationTarget(machines, item.source_machine_id)}</a>}
        <div className="actions">
          <Button variant="outline" size="sm" disabled={!ready || !managedVerified || (!vm && item.task_content !== "clean")}
            title={t("Launch a new machine from this snapshot", "从此快照启动新机器")} onClick={() => modal("Restore", item)}>{t("New machine", "新建机器")}</Button>
          {choices.length > 0 && <DropdownMenu><DropdownMenuTrigger asChild><Button variant="ghost" size="icon-sm" aria-label={t("Snapshot actions for ", "快照操作： ") + snapshotName}><Ellipsis/></Button></DropdownMenuTrigger>
            <DropdownMenuContent align="end">{choices.map(mode => <DropdownMenuItem key={mode} onSelect={() => modal(mode, item)}>{mode === "Rollback" ? t("Rollback in place", "原地回滚") : snapshotAction(mode)}</DropdownMenuItem>)}</DropdownMenuContent></DropdownMenu>}
        </div>
      </div>
      {transfer && <SnapshotTransferStatus key={transfer} operation={transfer} revision={revision} />}
      <details className="disclosure"><summary>{t("Artifact details", "快照文件详情")}</summary><Details value={{
        snapshot_id: item.snapshot_id, bytes: item.size_bytes, sha256: item.sha256, provenance: item.provenance, vm_provenance: item.vm_provenance,
        closure_verified: item.closure_verified_at, restore_verified: item.restore_verified_at, residency: item.residency,
        closure_digest: item.closure_digest, bundle_digest: item.bundle_digest, reader_id: item.reader_id, remote_committed_at: item.remote_committed_at,
      }}/></details>
      <CaptureDetails item={item} />
    </div>
  })}</div>
  if (directory) return <><Callout error={error} />{rows}</>
  if (machine && captures && !captures.length && !history.error) {
    const vm = bundleBound(machine)
    const blocked = vm ? vmBlock : cleanBlock && recoveryBlock
    const captureCommand = vm && fullStateBlock(machine, "state.checkpoint") === undefined
      ? "pock snapshots capture-vm " + machineCLIArg(machine.name)
      : "pock snapshots capture " + machineCLIArg(machine.name) + (vm ? " --capture-mode vm" : "")
    return <WorkspaceGuide label={t("No snapshots yet", "暂无快照")} title={t("Save this machine’s state", "保存机器状态")}
      description={t("Capture the supported Guest state and restore it at a later point.", "保存当前支持的客户机状态，以便稍后恢复。")}
      actions={<Button disabled={Boolean(blocked)} title={blocked} onClick={() => captureMachine(machine, actions, vm)}>{t("Create snapshot", "创建快照")}</Button>}
      commands={[t("# Save this machine's state", "# 保存机器状态"), captureCommand,
        "", t("# List its snapshots", "# 列出机器快照"), "pock snapshots list " + machineCLIArg(machine.name)]} />
  }
  return <>
    <Section title={t("Snapshot history", "快照历史")} actions={<>
      <button onClick={() => actions.dialog({
        title: t("Import snapshot", "导入快照"), fields: [{ name: "archive", label: t("Snapshot archive", "快照归档文件"), type: "file", required: true }],
        act: async form => {
          const file = form.get("archive") as File
          const digest = await fileDigest(file)
          return actions.tracked(intent => api.upload("snapshots/import", file, { method: "POST", sha256: digest, intent }))
        }
      })}>{t("Import", "导入")}</button>
      {machine && <button className="primary" disabled={Boolean(cleanBlock && recoveryBlock)} onClick={() => captureMachine(machine, actions, false)}>{t("Capture", "保存")}</button>}
      {machine && bundleBound(machine) && <button disabled={Boolean(vmBlock)} onClick={() => captureMachine(machine, actions, true)}>{t("Capture VM snapshot", "创建虚拟机快照")}</button>}</>}>
      <FeatureStatus reason={cleanBlock && t("Clean checkpoint · ", "干净检查点 · ") + cleanBlock} />
      <FeatureStatus reason={recoveryBlock && t("Active recovery · ", "状态恢复 · ") + recoveryBlock} />
      {machine && bundleBound(machine) && <FeatureStatus reason={vmBlock && t("VM checkpoint · ", "虚拟机检查点 · ") + vmBlock} />}
      <Callout error={history.error} /><Callout error={error} />
      {!captures?.length && !history.error && <p className="empty" role="status">{captures ? t("No snapshots yet.", "暂无快照。") : t("Loading snapshots…", "正在加载快照…")}</p>}
      {rows}
    </Section>
  </>
}

function CaptureDetails({ item }: { item: SnapshotRecord }) {
  const summary = item.capture_summary
  const config = summary?.configuration
  const spec = config?.status === "verified" ? config.spec : undefined
  const resources = spec?.resources
  return <details className="disclosure">
    <summary>{t("Captured configuration", "已保存的配置")}</summary>
    <Details value={{
      configuration: config?.status === "verified" ? t("Verified", "已验证") : t("No capture record", "暂无捕获记录"),
      source_revision: config?.source_machine_revision,
      CPU: resources?.cpu_count, memory_MiB: resources?.memory_mib,
      guest_storage_GiB: resources?.storage_gib, boot_mode: spec?.boot_mode,
      template: spec?.template_id ?? config?.template_id,
      RAM: summary?.ram ? label(summary.ram) : undefined, RAM_bytes: summary?.ram_bytes,
      disks: summary?.disks, restore_policies: summary?.restore_policies?.map(label).join(", "),
      source: config?.source, specification_digest: config?.spec_digest,
      manifest_digest: config?.manifest_digest, verified: summary?.verified_at ? time(summary.verified_at) : undefined,
      reason: config?.reason_code ?? summary?.reason_code,
    }} />
  </details>
}


function leaseDescription(lease: RunningLease) {
  if (lease.state === "suspect") {
    return lease.release_reason === "host boot changed"
      ? t("The host restarted. This lease still protects the machine.", "宿主机已重启，此租约仍在保护机器。")
      : t("Renewal is overdue. This lease still protects the machine.", "续期已逾时，此租约仍在保护机器。")
  }
  if (lease.state === "released") {
    return lease.release_reason === "expired" ? t("The lease expired and its protection ended.", "租约已过期，保护已结束。") : t("Lease protection ended.", "租约保护已结束。")
  }
  return lease.semantics_version === 2 ? t("Protection ends at expiry.", "保护将于租约到期时结束。") : t("Protection continues until release.", "保护将持续到释放租约。")
}

function activityBlocker(blocker: string) {
  const parts = blocker.split(":")
  if (!parts.includes("unknown")) return blocker
  const source = parts.filter(part => part !== "unknown").join(" / ").replaceAll("_", " ")
  return t(`Automatic sleep is waiting for a report from ${source || "activity monitoring"}.`, `自动休眠正在等待${source || "活动监测"}上报状态。`)
}

function Activity({ machine, actions, revision, policyOnly = false }: Context & { policyOnly?: boolean }) {
  const advanced = useAdvancedMode()
  const policy = machine.lifecycle_policy
  const blockers = policy?.effective_blockers ?? policy?.worker?.blockers ?? machine.blocked_reasons
  const base = machinePath(machine.machine_id)
  const leases = useCollection<RunningLease>(policyOnly ? "" : base + "/leases", revision)
  const [newLease, setNewLease] = useState<Record<string, unknown>>()
  const changeLease = (lease: RunningLease, release: boolean) => actions.dialog({
    title: release ? t("Release lease", "释放租约") : t("Renew lease", "续订租约"),
    fields: [
      { name: "lease_token", label: t("Lease token", "租约令牌"), type: "password", required: true },
      ...(release ? [] : [{ name: "ttl_seconds", label: t("Duration (seconds)", "持续时间（秒）"), type: "number" as const, min: 1, value: 300 }])
    ],
    act: form => actions.mutate("leases/" + segment(lease.lease_id), {
      lease_token: str(form, "lease_token"), ...(release ? {} : { ttl_seconds: num(form, "ttl_seconds") })
    }, { method: release ? "DELETE" : "PATCH", revision: lease.revision })
  })
  return <>
    {policy?.supported ? <Section title={t("Lifecycle policy", "生命周期策略")} actions={<button disabled={policy.desired_revision !== policy.applied_revision} onClick={() => actions.dialog({
      title: t("Edit lifecycle policy", "编辑生命周期策略"), submit: t("Apply", "应用"), sheet: true, fields: policyFields(policy.desired),
      act: form => {
        const overrides = policyOverrides(form, policy.desired)
        if (!Object.keys(overrides).length) throw new Error(t("Choose a policy setting to change.", "请先修改至少一项策略设置。"))
        return actions.mutate(base, { expected_generation: machine.binding_generation,
          expected_policy_revision: policy.desired_revision, lifecycle_policy: overrides },
          { method: "PATCH", revision: machine.revision })
      },
    })}>{t("Configure", "配置")}</button>}>
      <div className={styles.policyStatus}>
        <State value={policy.effective_status ?? "unknown"} />
        <span>{policy.source === "default" ? t("Inherited from platform defaults", "继承平台默认设置") : policy.source === "override" ? t("Machine override", "机器自定义策略") : label(policy.source)}</span>
        {advanced && policy.operation_id && <a href={"#/operations/" + segment(policy.operation_id)}>{t("View policy operation", "查看策略操作")}</a>}
      </div>
      {policy.desired_revision !== policy.applied_revision && <p className={styles.note}>{t("The requested policy is revision", "请求的策略版本：")}{" "}{policy.desired_revision}{t(". The active policy is revision", "，当前生效版本：")}{" "}{policy.applied_revision}.</p>}
      <Details value={{ source: policy.source, default_revision: policy.default_revision, desired_revision: policy.desired_revision,
        applied_revision: policy.applied_revision, effective_status: policy.effective_status, keep_running: policy.applied?.keep_running, standby_after_seconds: policy.applied?.standby_after_seconds,
        hibernate_after_seconds: policy.applied?.hibernate_after_seconds, idle_seconds: policy.worker?.idle_ms == null ? undefined : Math.floor(policy.worker.idle_ms / 1000),
        overrides: policy.overrides, blockers: blockers?.map(activityBlocker), worker_power: policy.worker?.power,
        next_action: policy.worker?.next_action?.kind, next_action_origin: policy.worker?.next_action?.origin,
        eligible_after_seconds: policy.worker?.next_action && Math.ceil(policy.worker.next_action.eligible_after_ms / 1000),
        last_decision: policy.worker?.last_decision, last_error: policy.last_error }} />
      {policy.worker && <details className="disclosure"><summary>{t("Worker activity observations", "工作节点活动记录")}</summary>
        <Details value={{
          worker_power: policy.worker.power, execution_epoch: policy.worker.execution_epoch,
          collector_generation: policy.worker.collector_generation,
          activity: Object.fromEntries(Object.entries(policy.worker.collectors ?? {}).map(([key, value]) =>
            [key, value.fresh === undefined ? undefined : value.fresh ? t("Current", "当前") : t("Stale", "已过时")])),
          pressure_admission: policy.worker.pressure?.admission_throttled ? t("Throttled", "已限流") : undefined,
        }} />
      </details>}
    </Section> : bundleBound(machine) ? <Section title={t("Lifecycle policy", "生命周期策略")}>
      <p className={styles.note}>{t("Lifecycle policy support has not been verified for this machine.", "尚未验证此机器是否支持生命周期策略。")}</p>
    </Section> : <Section title={t("Idle policy", "空闲策略")} actions={<button onClick={() => actions.dialog({
      title: t("Configure idle policy", "配置空闲策略"), submit: t("Save", "保存"),
      fields: [{ name: "enabled", label: t("Automatically pause when idle", "空闲时自动暂停"), type: "checkbox", value: machine.idle_policy?.enabled },
        { name: "keep_running", label: t("Keep running", "保持运行"), type: "checkbox", value: machine.keep_running },
        { name: "timeout_seconds", label: t("Idle timeout (seconds)", "空闲超时（秒）"), type: "number", min: 1, value: machine.idle_policy?.timeout_seconds, required: true }],
      act: form => actions.mutate(base, {
        idle_policy: { enabled: form.has("enabled"), timeout_seconds: num(form, "timeout_seconds") }, keep_running: form.has("keep_running"), expected_generation: machine.binding_generation
      }, { method: "PATCH", revision: machine.revision })
    })}>{t("Configure", "配置")}</button>}>
      <p className="policy-note">{t("Authorized access can wake a hibernated machine when its policy permits.", "策略允许时，授权访问可唤醒休眠的机器。")}</p>
      <FeatureStatus reason={capabilityReason(machine, "automatic_idle")} />
      <Details value={{ enabled: machine.idle_policy?.enabled, timeout_seconds: machine.idle_policy?.timeout_seconds, keep_running: machine.keep_running,
        effective_status: policy?.effective_status, blockers: blockers?.map(activityBlocker), last_activity: time(machine.last_user_activity_at) }} />
    </Section>}
    {!policyOnly && <Section title={t("Leases", "租约")} actions={<button onClick={() => actions.dialog({
      title: t("Acquire keep-running lease", "创建保活租约"),
      fields: [{ name: "reason", label: t("Reason", "原因"), required: true }, { name: "ttl_seconds", label: t("Duration (seconds)", "持续时间（秒）"), type: "number", min: 1, value: 300 }],
      act: async form => setNewLease(await actions.mutate<Record<string, unknown>>(base + "/leases", {
        reason: str(form, "reason"), ttl_seconds: num(form, "ttl_seconds"), ...(policy?.supported ? { semantics_version: 2 } : {})
      }, { revision: machine.revision }))
    })}>{t("Acquire lease", "创建租约")}</button>}>
      <Callout error={leases.error} />
      {newLease && <Details value={newLease} />}
      <div className="rows">{leases.items?.map(lease => <div className="row" key={lease.lease_id}>
        <strong>{t("Keep-running lease", "保活租约")}</strong><State value={lease.state === "released" && lease.release_reason === "expired" ? "expired" : lease.state} /><span>{lease.reason}</span><span>{time(lease.expires_at)}</span><small>{leaseDescription(lease)}</small>
        <button disabled={lease.state === "released"} onClick={() => changeLease(lease, false)}>{t("Renew", "续订")}</button><button disabled={lease.state === "released"} onClick={() => changeLease(lease, true)}>{t("Release", "释放")}</button>
      </div>)}</div>
    </Section>}
  </>
}
