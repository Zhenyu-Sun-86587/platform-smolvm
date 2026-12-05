import { useAdvancedMode } from "./advanced-mode"
import { friendlyText } from "./display"
import { t } from "./i18n"
import { useState } from "react"
import type { ReactNode } from "react"
import * as Dropdown from "@radix-ui/react-dropdown-menu"
import {
  Activity, ArrowUpRight, Check, ChevronLeft, ChevronRight, Cpu,
  GitFork, Layers3, MapPin, MemoryStick, Plus, Search, Server, Smartphone, Terminal, Users, X,
} from "lucide-react"
import type { BootMode, Machine, MachineMetrics, Operation, Page, SystemMetrics, WarmPoolStatus, Worker } from "../../sdk/typescript/src/index"
import { fixtureScene, metricAvailability, metricNumber, useCollection } from "./api"
import { MachineLabelFilter, machineLabelQuery } from "./features/machine-spec/MachineLabelFilter"
import { Callout, label, machinePowerState, machinePressureNotice, segment, time, useRemote } from "./common"
import { operationAction, operationTarget } from "./features/operations/OperationResults"
import { terminalHref } from "./routes"
import { changePower, ConnectDialog, hasManagedSSH, WorkspaceActions } from "./workspace-actions"
import { Button, EmptyState, PageHeader, StatusBadge } from "./ui"
import { CreateMachineDialog } from "./features/machines/CreateMachineDialog"
import { DocumentationLink } from "./features/catalog/DocumentationLink"
import { DashboardIntro } from "./features/dashboard/DashboardIntro"
import styles from "./features/machines/machines.module.css"
import dashboard from "./features/dashboard/dashboard.module.css"
import type { Actions } from "./main"

export { CreateMachineDialog } from "./features/machines/CreateMachineDialog"

const memory = (mib: number) => mib >= 1024
  ? `${(mib / 1024).toLocaleString(undefined, { maximumFractionDigits: 2 })} GiB`
  : `${mib} MiB`
const regions = () => [
  { value: "all", label: t("All regions", "所有地区") }, { value: "fra", label: t("Frankfurt", "法兰克福") }, { value: "nyc", label: t("New York", "纽约") },
]
const referenceRegion = (machine: Machine) => machine.machine_id === "fixture-cedar" ? "nyc" : "fra"

type Props = {
  principal?: string; rows?: Machine[]; error: unknown; actions: Actions; revision: number; defaultBoot?: BootMode; create?: boolean }
type Options = { value: string; label: string }[]
type Filter = "status" | "runtime" | "region" | "search" | "ownership"

function FilterMenu({ name, icon, items, value, open, onOpenChange, onChange }: {
  name: string; icon: ReactNode; items: Options; value: string; open: boolean
  onOpenChange: (open: boolean) => void; onChange: (value: string) => void
}) {
  const current = items.find(item => item.value === value)?.label
  return <Dropdown.Root modal={false} open={open} onOpenChange={onOpenChange}>
    <Dropdown.Trigger className={styles.filterButton} title={name} aria-label={name} data-filtered={value !== "all"}>
      {icon}{open && <span>{current}</span>}
    </Dropdown.Trigger>
    <Dropdown.Portal><Dropdown.Content className={styles.filterMenu} align="end" sideOffset={5}>
      <Dropdown.RadioGroup value={value} onValueChange={onChange}>
        {items.map(item => <Dropdown.RadioItem className={styles.filterOption} key={item.value} value={item.value}>
          {item.label}<Dropdown.ItemIndicator><Check size={14} /></Dropdown.ItemIndicator>
        </Dropdown.RadioItem>)}
      </Dropdown.RadioGroup>
    </Dropdown.Content></Dropdown.Portal>
  </Dropdown.Root>
}

function CurrentUsage({ machine, revision }: { machine: Machine; revision: number }) {
  const running = machinePowerState(machine) === "running"
  const metric = useRemote<MachineMetrics>(running ? `machines/${segment(machine.machine_id)}/metrics` : "", revision)
  const sample = metric.data
  const availability = metricAvailability(sample, machine)
  const observedAt = sample?.observed_at && time(sample.observed_at)
  if (sample?.scope !== "machine" || !running || availability === "unavailable" || availability === "unknown") {
    if (!fixtureScene) return null
    return <span className={styles.usage} title={metric.error instanceof Error ? friendlyText(metric.error.message) : undefined}>{t("Metrics unavailable", "暂无指标")}</span>
  }
  if (availability === "stale") return <span className={styles.usage} title={observedAt}>{t("Metrics stale", "指标已过期")}</span>
  const measurements = [[sample.memory_mb, t("MEM", "内存")], [sample.disk_used_mb, t("DSK", "磁盘")]] as const
  const formatted = measurements.flatMap(([value, title]) => {
    const measured = metricNumber(value)
    return measured === undefined ? [] : [`${title} ${measured} MB`]
  })
  if (!formatted.length && !fixtureScene) return null
  return <span className={styles.usage} title={observedAt}>{formatted.join(" · ") || t("Metrics unavailable", "暂无指标")}</span>
}

function MachineCard({ machine, actions, revision }: { machine: Machine; actions: Actions; revision: number }) {
  const r = machine.resources ?? machine.spec?.resources
  const state = machinePowerState(machine)
  const pressure = machinePressureNotice(machine)
  const region = fixtureScene ? referenceRegion(machine) : undefined
  const health = machine.health?.guest_management ?? machine.guest_management_status
  const href = "#/machines/" + segment(machine.machine_id)
  const lineage = fixtureScene && machine.machine_id === "fixture-fork" ? t("Forked from atlas-dev", "派生自 atlas-dev") : undefined
  return <article className={styles.machineCard} data-power={state} data-fixture={Boolean(fixtureScene)}>
    <a href={href} className={styles.machineLink} title={machine.name}>
      <span className={styles.dot} aria-hidden="true" />
      <span className={styles.machineIdentity}>
        <strong>{machine.name}</strong>
        <small>{r ? [`${r.cpu_count} vCPU`, memory(r.memory_mib), r.storage_gib == null ? "" : t(`${r.storage_gib} GiB disk`, `${r.storage_gib} GiB 磁盘`)].filter(Boolean).join(" · ") : t("Resources unavailable", "暂无资源信息")}</small>
      </span>
    </a>
    <div className={styles.machineTags}>
      {region && <span className={`state ${styles.tag}`}>{region}</span>}
      {fixtureScene && <span className={`state ${styles.tag}`}>{t("Mine", "我的")}</span>}
      {!fixtureScene && machine.boot_mode && <span className={`state ${styles.tag}`}>{machine.boot_mode === "system" ? t("System VM", "系统虚拟机") : "OCI"}</span>}
      {state !== "unknown" && <span className={`state ${styles.powerBadge}`}>{label(state)}</span>}
      {pressure && <span className={`state ${pressure.tone}`} title={friendlyText(pressure.detail)}><i aria-hidden="true" />{pressure.badge}</span>}
    </div>
    <div className={styles.machineContext} title={friendlyText(pressure?.detail ?? machine.blocked_reasons?.join(", "))}>
      {pressure ? <><Server size={13} />{friendlyText(pressure.detail)}</>
        : lineage ? <><GitFork size={13} />{lineage}</> : fixtureScene ? <><Server size={13} />{t("Standalone", "独立机器")}</> :
        <><Server size={13} />{health && health !== "unknown" ? t(`Guest ${label(health).toLowerCase()}`, `客户机 ${label(health)}`) : t("Guest machine", "客户机")}</>}
    </div>
    <div className={styles.machineUsage}>
      {fixtureScene && <span className={styles.cpuPlaceholder} aria-label={t("CPU utilization unavailable", "暂无 CPU 使用率")}>CPU <span aria-hidden="true" /></span>}
      <CurrentUsage machine={machine} revision={revision} />
      {lineage && <span className={styles.mobileLineage} title={lineage}><GitFork size={12} />{lineage}</span>}
    </div>
    <div className={styles.machineActions}>
      {pressure && <Button size="sm" variant="primary" disabled={actions.powerPending.has(machine.machine_id)} onClick={() => changePower(machine, actions, pressure.action)}>
        {pressure.action === "wake" ? t("Wake", "唤醒") : t("Start", "启动")}
      </Button>}
      <WorkspaceActions machine={machine} actions={actions} compact surface="row" />
    </div>
  </article>
}

const creationScenarios = new Set(["03", "36", "43", "create-suggesting", "create-pending", "create-failed", "create-ready"])

function useCreate(create: boolean | undefined, showFixture = false) {
  const initial = fixtureScene && showFixture && creationScenarios.has(fixtureScene) ? fixtureScene : ""
  const [local, setLocal] = useState(Boolean(initial))
  return {
    open: local || create,
    show: () => setLocal(true),
    close: () => {
      setLocal(false)
      const [path, query] = location.hash.split("?")
      const params = new URLSearchParams(query)
      if (params.get("action") !== "new") return
      params.delete("action")
      location.hash = path + (params.size ? `?${params}` : "")
    },
  }
}

export function MachineList({ principal, rows: allRows, error: listError, actions, revision, defaultBoot, create }: Props) {
  const demo = Boolean(fixtureScene)
  const filteredRegions = ["02", "03", "04", "15", "19", "36", "41", "42", "43", "44"].includes(fixtureScene ?? "")
  const dialog = useCreate(create, true)
  const [search, setSearch] = useState("")
  const [status, setStatus] = useState("all")
  const [runtime, setRuntime] = useState("all")
  const [region, setRegion] = useState(filteredRegions ? "fra" : "all")
  const [ownership, setOwnership] = useState("all")
  const [filter, setFilter] = useState<Filter | null>(fixtureScene === "15" ? "region" : fixtureScene === "19" ? "status" : null)
  const [page, setPage] = useState(0)
  const [selectors, setSelectors] = useState<string[]>([])
  const labels = useCollection<Machine>(selectors.length ? machineLabelQuery(selectors) : "", revision)
  const rows = selectors.length ? labels.items : allRows
  const error = selectors.length ? labels.error : listError
  const data = rows ?? []
  const allStates = ["running", "standby", "hibernated", "stopped", "unknown"]
  const states = Array.from(new Set([...allStates, ...data.map(machinePowerState)]))
  const runtimes = Array.from(new Set(data.flatMap(machine => machine.binding?.runtime_instance_id ? [machine.binding.runtime_instance_id] : [])))
  const ownershipOptions = [["all", t("All", "全部")], ["mine", t("Mine", "我的")], ["organization", t("Organization", "组织")], ["others", t("Not mine", "其他成员")]].map(([value, label]) => ({ value, label }))
  const matching = data.filter(m =>
    (status === "all" || machinePowerState(m) === status) &&
    (runtime === "all" || m.binding?.runtime_instance_id === runtime) &&
    (region === "all" || referenceRegion(m) === region) &&
    (ownership === "all" ||
      ownership === "mine" && (!m.owner_principal_id || m.owner_principal_id === principal) ||
      ownership === "organization" && m.visibility === "shared" ||
      ownership === "others" && Boolean(m.owner_principal_id && m.owner_principal_id !== principal)) &&
    `${m.name} ${m.machine_id} ${m.template_id}`.toLowerCase().includes(search.trim().toLowerCase()),
  )
  const lastPage = Math.max(0, Math.ceil(matching.length / 10) - 1)
  const current = Math.min(lastPage, page)
  const selectFilter = (key: Filter) => (open: boolean) => setFilter(previous => open ? key : previous === key ? null : previous)
  const apply = (change: (value: string) => void) => (value: string) => { change(value); setPage(0) }
  const clear = () => {
    setSearch(""); setStatus("all"); setRuntime("all"); setRegion("all"); setOwnership("all"); setSelectors([]); setPage(0)
  }
  const filtered = data.length > 0 || selectors.length > 0
  const otherRegionName = region === "fra" ? t("New York", "纽约") : t("Frankfurt", "法兰克福")
  const otherRegion = data.filter(machine => referenceRegion(machine) !== region).length

  return <>
    <PageHeader title={t("Machines", "机器")} className={styles.pageHeading} icon={<Server />} description={t("Live and stopped environments across your workspace.", "查看和管理工作区中的所有机器。")}
      actions={<><DocumentationLink className={styles.docsLink} icon={false} /><Button variant="primary" onClick={dialog.show}><Plus size={15} /> {t("New machine", "新建机器")}</Button></>} />
    <Callout error={error} />
    <div className={styles.toolbar}>
      <div className={styles.scopes} aria-label={t("Machine scope", "机器范围")}>
        {(demo ? ownershipOptions : [{ value: "all", label: t("All machines", "全部机器") }]).map(item =>
          <button type="button" key={item.value} aria-pressed={ownership === item.value} onClick={() => apply(setOwnership)(item.value)}>{item.label}</button>)}
      </div>
      <div className={styles.filters}>
        {demo && <div className={styles.mobileScopes}><FilterMenu name={t("Machine scope", "机器范围")} icon={<Users size={15} />} items={ownershipOptions}
          value={ownership} open={filter === "ownership"} onOpenChange={selectFilter("ownership")} onChange={apply(setOwnership)} /></div>}
        <FilterMenu name={t("Filter by status", "按状态筛选")} icon={<Activity size={15} />} value={status} open={filter === "status"}
          onOpenChange={selectFilter("status")} onChange={apply(setStatus)}
          items={[{ value: "all", label: t("All statuses", "所有状态") }, ...states.map(value => ({ value, label: label(value) }))]} />
        {runtimes.length > 1 && !demo && <FilterMenu name={t("Filter by runtime", "按运行时筛选")} icon={<Server size={15} />} value={runtime} open={filter === "runtime"}
          onOpenChange={selectFilter("runtime")} onChange={apply(setRuntime)}
          items={[{ value: "all", label: t("All runtimes", "所有运行时") }, ...runtimes.map((value, index) => ({ value, label: t(`Runtime ${index + 1}`, `运行时 ${index + 1}`) }))]} />}
        {demo && <FilterMenu name={t("Filter by region", "按地区筛选")} icon={<MapPin size={15} />} items={regions()}
          value={region} open={filter === "region"} onOpenChange={selectFilter("region")} onChange={apply(setRegion)} />}
        <button type="button" className={styles.filterButton} aria-label={t("Search machines", "搜索机器")} title={t("Search machines", "搜索机器")}
          aria-expanded={filter === "search"} data-filtered={Boolean(search)}
          onClick={() => selectFilter("search")(filter !== "search")}><Search size={15} /></button>
      </div>
    </div>
    {!demo && <MachineLabelFilter selectors={selectors} onChange={values => { setSelectors(values); setPage(0) }} />}
    {filter === "search" && <form className={styles.search} onSubmit={event => { event.preventDefault(); setFilter(null) }}>
      <Search size={15} /><input value={search} placeholder={t("Search by name or template", "按名称或模板搜索")}
        aria-label={t("Search by name or template", "按名称或模板搜索")} autoFocus onChange={event => apply(setSearch)(event.target.value)}
        onKeyDown={event => { if (event.key === "Escape") { event.stopPropagation(); setFilter(null) } }} />
      <button type="button" aria-label={t("Clear search", "清除搜索")} onClick={() => apply(setSearch)("")}><X size={14} /></button>
    </form>}
    {demo && region !== "all" && otherRegion > 0 && <p className={styles.contextNote}>{t(`${otherRegion} ${otherRegion === 1 ? "machine" : "machines"} in ${otherRegionName}.`, `${otherRegionName}有 ${otherRegion} 台机器。`)}{" "}
      <button type="button" onClick={() => apply(setRegion)("all")}>{t("Show all regions", "显示所有地区")}</button></p>}
    <div className={styles.machineList}>
      {matching.slice(current * 10, current * 10 + 10).map(machine => <MachineCard key={machine.machine_id} machine={machine} actions={actions} revision={revision} />)}
      {!rows && !error && <div className={styles.skeleton} role="status" aria-label={t("Loading machines", "正在加载机器")} />}
      {rows && !matching.length && <EmptyState icon={<Server />} title={filtered ? t("No matching machines", "未找到匹配的机器") : t("No machines yet", "暂无机器")}
        description={filtered ? t("Change the filters to find machines.", "调整筛选条件后再试。") : t("Create a machine from a local template to open your first workspace.", "从本地模板创建第一台机器。")}
        action={<Button variant="secondary" onClick={filtered ? clear : dialog.show}>{filtered ? t("Clear filters", "清除筛选") : t("New machine", "新建机器")}</Button>} />}
    </div>
    {lastPage > 0 && <div className={styles.pagination}>
      <span>{t(`${matching.length} machines`, `共 ${matching.length} 台机器`)}</span><span>
        <Button size="icon" variant="ghost" disabled={current === 0} aria-label={t("Previous page", "上一页")} onClick={() => setPage(current - 1)}><ChevronLeft size={16} /></Button>
        {current + 1} / {lastPage + 1}
        <Button size="icon" variant="ghost" disabled={current === lastPage} aria-label={t("Next page", "下一页")} onClick={() => setPage(current + 1)}><ChevronRight size={16} /></Button>
      </span>
    </div>}
    {dialog.open && <CreateMachineDialog machines={allRows} actions={actions} revision={revision} defaultBoot={defaultBoot} close={dialog.close} />}
  </>
}

export function Dashboard({ rows, error, actions, revision, defaultBoot, create, onSearch, username }: Props & {
  onSearch?: () => void; username?: string
}) {
  const dialog = useCreate(create)
  const [connectID, setConnectID] = useState<string>()
  const advanced = useAdvancedMode()
  const ops = useRemote<Page<Operation>>(advanced ? "operations?limit=4" : "", revision)
  const metrics = useRemote<SystemMetrics>(advanced ? "system/metrics" : "", revision)
  const machines = rows ?? []
  const running = machines.find(machine => machinePowerState(machine) === "running" &&
    (machine.health?.guest_management ?? machine.guest_management_status) === "ready")
  const terminalMachine = running ?? machines.find(machine => machinePowerState(machine) === "standby")
  const sshMachine = fixtureScene === "45" ? running : machines.find(hasManagedSSH)
  const connect = machines.find(machine => machine.machine_id === connectID)
  const warmPool = useCollection<WarmPoolStatus>(fixtureScene || !advanced ? "" : "warm-pool", revision)
  const workers = useCollection<Worker>(fixtureScene || !advanced ? "" : "workers", revision)
  const pressure = (workers.items ?? []).flatMap(worker => {
    if (!worker.fresh_budget || !worker.sample) return []
    const { budget, pressure } = worker.sample
    if (pressure?.memory_stalled || pressure?.disk_stalled) return ["elevated"]
    return budget.pressure?.level ? [budget.pressure.level] : pressure ? ["normal"] : []
  })
  const readySlots = warmPool.items?.reduce((n, slot) => n + slot.ready_slots, 0)
  const allocation = machines.reduce((total, machine) => {
    const r = machine.resources ?? machine.spec?.resources
    if (!r) return total
    return {
      reported: total.reported + 1,
      cpu: total.cpu + r.cpu_count, memory: total.memory + r.memory_mib,
    }
  }, { cpu: 0, memory: 0, reported: 0 })
  const now = fixtureScene ? new Date("2026-11-26T12:00:00Z") : new Date()
  const date = new Intl.DateTimeFormat(t("en", "zh-CN"), { weekday: "long", month: "long", day: "numeric", ...(fixtureScene ? { timeZone: "UTC" } : {}) }).format(now)
  const observation = metrics.data
  const availability = metricAvailability(observation)
  const sampled = availability === "available" || availability === "partial"
  const samples = [
    { title: t("CPU in use", "已用 CPU"), value: observation?.used_cpus, unit: "vCPU" },
    { title: t("Memory in use", "已用内存"), value: observation?.used_memory_mb, unit: "MB" },
    { title: t("Disk in use", "已用磁盘"), value: observation?.used_disk_gb, unit: "GB" },
  ].filter(sample => sampled && metricNumber(sample.value) !== undefined)
  return <div className={dashboard.page}>
    {(!fixtureScene || fixtureScene === "01") && <DashboardIntro />}
    <section className={dashboard.greeting}>
      <time dateTime={now.toISOString()}>{date}</time>
      <h1>{username ? t(`Hello, ${username}`, `你好，${username}`) : t("Welcome to your workspace", "欢迎来到工作区")}</h1>
      {onSearch && <button type="button" className={dashboard.command} onClick={onSearch}><Search size={16} /><span>{t("Search your workspace", "搜索工作区")}</span><kbd>Ctrl B</kbd></button>}
      <div className={dashboard.shortcuts}>
        <Button size="sm" variant="secondary" onClick={dialog.show}><Plus size={14} /> {t("New machine", "新建机器")}</Button>
        {sshMachine && <Button size="sm" onClick={() => setConnectID(sshMachine.machine_id)}><Smartphone size={14} /> {fixtureScene === "45" ? t("SSH app", "SSH 应用") : "SSH"} · {sshMachine.name}</Button>}
        {terminalMachine && <a href={terminalHref(terminalMachine.machine_id)} target="_blank" rel="noopener noreferrer"><Terminal size={14} /> {t("Web terminal ·", "网页终端 ·")} {terminalMachine.name}</a>}
        <a href="#/machines"><Server size={14} /> {t("All machines", "全部机器")}</a>
        <a href="#/snapshots"><Layers3 size={14} /> {t("Snapshots", "快照")}</a>
        {advanced && !fixtureScene && <a href="#/operations"><Activity size={14} /> {t("Operations", "操作")}</a>}
        <DocumentationLink />
      </div>
    </section>
    <section className={dashboard.fleet}>
      <header><h2>{t("Your machines", "我的机器")}</h2>{rows && <span>{Math.min(4, machines.length)}/{machines.length}</span>}</header>
      <Callout error={error} />
      {!rows && !error && <div className={styles.skeleton} role="status" aria-label={t("Loading machines", "正在加载机器")} />}
      {rows && !rows.length && <EmptyState icon={<Server />} title={t("No machines yet", "暂无机器")} action={<Button onClick={dialog.show}><Plus size={14} /> {t("New machine", "新建机器")}</Button>} />}
      <div className={styles.machineList}>{machines.slice(0, 4).map(machine =>
        <MachineCard key={machine.machine_id} machine={machine} actions={actions} revision={revision} />)}</div>
    </section>
    {!fixtureScene && <div className={dashboard.resources}>
      {advanced && <section>
        <header><h2>{t("Recent operations", "最近操作")}</h2><a href="#/operations">{t("View all", "查看全部")} <ArrowUpRight size={13} /></a></header>
        <Callout error={ops.error} />
        {ops.data?.items.map(item => <a className={dashboard.operation} key={item.operation_id} href={`#/operations/${segment(item.operation_id)}`}>
          <span>{operationAction(item.kind)}<small>{item.machine_name || operationTarget(rows, item.machine_id ?? item.source_machine_id)}</small></span>
          <StatusBadge value={item.state} />
        </a>)}
        {ops.data?.items.length === 0 && <p>{t("No operations yet.", "暂无操作记录。")}</p>}
      </section>}
      <section>
        <header><h2>{t("Workspace overview", "工作区概览")}</h2></header>
        <dl className={dashboard.powerCounts}>
          {["running", "standby", "stopped", "hibernated"].map(state =>
            <div key={state}><dt>{label(state)}</dt><dd>{rows ? machines.filter(m => machinePowerState(m) === state).length : "—"}</dd></div>)}
        </dl>
        {advanced && <div className={dashboard.resource}><Layers3 size={16} /><span>{t("Warm pool", "预热池")}</span>
          <strong>{warmPool.items?.length ? t(`${readySlots} ready`, `已就绪 ${readySlots} 个`) : warmPool.items ? t("Not configured", "未配置") : "—"}</strong></div>}
        <div className={dashboard.resource}><Cpu size={16} /><span>{t("Allocated CPU", "已分配 CPU")}</span><strong>{rows && allocation.reported === machines.length ? `${allocation.cpu} vCPU` : "—"}</strong></div>
        <div className={dashboard.resource}><MemoryStick size={16} /><span>{t("Allocated memory", "已分配内存")}</span><strong>{rows && allocation.reported === machines.length ? memory(allocation.memory) : "—"}</strong></div>
        {advanced && <div className={dashboard.resource}><Activity size={16} /><span>{t("Host pressure", "主机压力")}</span><strong>{pressure.length ? pressure.some(level => level !== "normal") ? t("Elevated", "偏高") : t("Normal", "正常") : "—"}</strong></div>}
        {advanced && samples.map(sample => <div className={dashboard.resource} key={sample.title}><span>{sample.title}</span><strong>{sample.value?.toLocaleString()} {sample.unit}</strong></div>)}
      </section>
    </div>}
    {dialog.open && <CreateMachineDialog machines={rows} actions={actions} revision={revision} defaultBoot={defaultBoot} close={dialog.close} />}
    {connect && <ConnectDialog machine={connect} actions={actions} open onOpenChange={open => { if (!open) setConnectID(undefined) }} />}
  </div>
}
