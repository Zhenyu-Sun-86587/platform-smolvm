import type { Actions } from "./main"
import { NewAutomation } from "./features/machine/NewAutomation"
import { friendlyText } from "./display"
import { t } from "./i18n"
import { Plus, ArrowUpRight, ListChecks, RefreshCw, Search, ZoomIn, ZoomOut } from "lucide-react"
import { useEffect, useRef, useState } from "react"
import type { Machine } from "../../sdk/typescript/src/index"
import { api, segment, useCollection } from "./api"
import { Callout, label, Records, Section, time, useRemote } from "./common"
import { CommandPreview } from "./features/catalog/CommandPreview"
import { machineHref } from "./routes"
import { Button, EmptyState, PageHeader, Skeleton } from "./ui"
import styles from "./automations.module.css"

type Binding = { toolkit: string; alias?: string; connection_id?: string; authorization_url?: string; status?: string }
type Registration = {
  id: string; kind: "schedule" | "trigger"; spec?: string; slug?: string; toolkit?: string; alias?: string;
  schema_hash?: string; config?: unknown; next_at?: string;
}
type Job = {
  id: string; machine_id: string; entry_path: string; name?: string; description?: string; schedule?: string; enabled?: boolean; generation: number; source_hash?: string; state: string;
  source_device_id?: string; source_binding?: "bound" | "unbound" | "unverified"; attempt?: number; next_attempt_at?: string; last_run_at?: string;
  bindings?: Binding[]; registrations?: Registration[]; task_id?: string; error?: string; error_code?: string;
}
type Summary = { name?: string; summary?: string }
type Node = { id: string; label: string; description: string }
type Document = Summary & {
  trigger_explanation?: string; overview?: string; behaviour?: string; notes?: string;
  nodes?: Node[]; edges?: { from: string; to: string }[];
}
type Description = {
  state: "missing" | "pending" | "ready" | "failed"; source_hash: string;
  truncated?: boolean; reason?: string; name?: string; document?: Document;
}

const filters = [["All", "全部"], ["Active", "活跃"], ["Needs attention", "需要处理"]] as const
type Filter = typeof filters[number][0]
const tabs = [["Overview", "概览"], ["Behaviour", "运行逻辑"], ["Integrations", "集成"], ["Notes", "备注"]] as const
type Tab = typeof tabs[number][0]
const activeStates = new Set(["running", "background", "retrying"])
const attentionStates = new Set(["blocked", "retrying", "failed", "auth_expired"])
const states: Record<string, [string, string]> = {
  running: ["Running", "运行中"],
  background: ["Background", "后台运行"],
  blocked: ["Waiting for authorization", "等待授权"],
  retrying: ["Retrying", "重试中"],
  failed: ["Failed", "失败"],
  auth_expired: ["Credentials expired", "凭证已失效"],
  exited: ["Exited", "已退出"],
  stopped: ["Stopped", "已停止"],
  paused: ["Paused", "已暂停"],
}
const jobPath = (id: string) => "automations/" + segment(id)
const entryName = (entry: string) => entry.split("/").at(-1) || entry

export function AutomationsPage({ machines, revision, machineId, selectedId, actions }: {
  machines?: Machine[]; revision: number; machineId?: string; selectedId?: string; actions: Actions;
}) {
  const [creating, setCreating] = useState(false)
  const [refresh, setRefresh] = useState(0)
  const [descRefresh, setDescRefresh] = useState(0)
  const [filter, setFilter] = useState<Filter>("All")
  const [search, setSearch] = useState("")
  const [selected, setSelected] = useState(selectedId ?? "")
  const [descriptions, setDescriptions] = useState<Record<string, Summary>>({})
  const path = machineId ? "automations?" + new URLSearchParams({ machine_id: machineId }) : "automations"
  const list = useCollection<Job>(path, revision + refresh)
  const jobKeys = list.items?.map(job => job.id).join(",") ?? ""
  const jobFingerprint = list.items?.map(job => `${job.id}:${job.state}:${job.entry_path}:${job.name ?? ""}`).join(",") ?? ""
  useEffect(() => setSelected(selectedId ?? ""), [selectedId, machineId])
  const pendingDescRef = useRef(false)
  useEffect(() => {
    const id = setInterval(() => {
      if (document.visibilityState === "visible") {
        setRefresh(value => value + 1)
        if (pendingDescRef.current) setDescRefresh(v => v + 1)
      }
    }, 4000)
    const onVisible = () => {
      if (document.visibilityState === "visible") {
        setRefresh(value => value + 1)
        if (pendingDescRef.current) setDescRefresh(v => v + 1)
      }
    }
    document.addEventListener("visibilitychange", onVisible)
    return () => {
      clearInterval(id)
      document.removeEventListener("visibilitychange", onVisible)
    }
  }, [])
  useEffect(() => {
    const keys = jobKeys ? jobKeys.split(",") : []
    if (!keys.length) {
      setDescriptions({})
      return
    }
    const abort = new AbortController()
    const pages: Promise<{ items: Record<string, Summary> }>[] = []
    for (let i = 0; i < keys.length; i += 24) {
      const query = new URLSearchParams(keys.slice(i, i + 24).map(id => ["job", id]))
      pages.push(api.get("automation-descriptions?" + query, abort.signal))
    }
    void Promise.all(pages).then(results => {
      if (!abort.signal.aborted) setDescriptions(Object.assign({}, ...results.map(value => value.items)))
    }).catch(() => {
      if (!abort.signal.aborted) setDescriptions({})
    })
    return () => abort.abort()
  }, [jobKeys, jobFingerprint, revision, descRefresh])
  pendingDescRef.current = Boolean(list.items?.some(job => !descriptions[job.id]?.name && !descriptions[job.id]?.summary))
  const machineNames = new Map(machines?.map(machine => [machine.machine_id, machine.name]))
  const query = search.trim().toLocaleLowerCase()
  const items = list.items?.filter(job => {
    if (filter === "Active" && !activeStates.has(job.state) && !job.enabled) return false
    if (filter === "Needs attention" && !attentionStates.has(job.state)) return false
    return ((job.name ?? "") + " " + job.entry_path + " " + (descriptions[job.id]?.name ?? "")).toLocaleLowerCase().includes(query)
  })
  const item = list.items?.find(job => job.id === selected)
  const refreshJobs = () => {
    setRefresh(value => value + 1)
    setDescRefresh(value => value + 1)
  }
  const create = <Button variant="primary" onClick={() => setCreating(true)}><Plus size={14} />{t("New automation")}</Button>
  return <>
    {!machineId && <PageHeader icon={<ListChecks />} title={t("Automations")} description={t("Manage schedules and event-driven jobs on your machines.")} actions={create} />}
    <div className={styles.page}>
    {list.items?.length === 0 ? <section className={styles.hero}>
      <small>◆ {t("Defined in code")}</small>
      <h2>{t("No automations yet")}</h2><p>{t("Run a command or a TypeScript script on a schedule, or trigger it manually.")}</p>{create}
    </section> : <>
    <Section title={machineId ? t("Automations", "自动化") : t("Jobs", "任务")} actions={<>{machineId && create}<Button onClick={refreshJobs}><RefreshCw size={14} />{t("Refresh", "刷新")}</Button></>}>
      <div className={styles.toolbar}>
        <div className={styles.tabs} aria-label={t("Filter jobs", "筛选任务")}>
          {filters.map(([value, zh]) => <Button key={value} size="sm" variant={value === filter ? "secondary" : "ghost"}
            aria-pressed={value === filter} onClick={() => setFilter(value)}>{t(value, zh)}</Button>)}
        </div>
        <label className={styles.search}><Search size={15} aria-hidden="true" />
          <input type="search" aria-label={t("Search automation names or paths", "搜索自动化名称或路径")} placeholder={t("Search names or paths", "搜索名称或路径")}
            value={search} onChange={event => setSearch(event.target.value)} />
        </label>
      </div>
      <Callout error={list.error} />
      {!list.items && !list.error && <Skeleton className="h-24" />}
      {items?.length === 0 && <EmptyState title={t("No matching automations", "没有匹配的自动化")} />}
      <div className={styles.jobs}>
        {items?.map(job => <button className={styles.job} type="button" key={job.id} aria-pressed={selected === job.id}
          onClick={() => setSelected(job.id)}>
          <div className={styles.jobTitle}>
            <strong>{friendlyText(descriptions[job.id]?.name || job.name || entryName(job.entry_path))}</strong>
            <JobState job={job} />
          </div>
          {(job.description || descriptions[job.id]?.summary) && <span>{friendlyText(job.description || descriptions[job.id]?.summary)}</span>}
          {job.schedule && <span>{job.schedule === "manual" ? t("Manual trigger") : job.schedule + " UTC"}</span>}
          <code>{friendlyText(job.entry_path)}</code>
          <span className="muted">
            {!machineId && <>{machineNames.get(job.machine_id) ?? t("Deleted machine", "已删除机器")} · </>}
            {job.last_run_at ? <>{t("Last run", "上次运行")} {time(job.last_run_at)}</> : t("No recorded execution", "暂无运行记录")}
          </span>
        </button>)}
      </div>
    </Section>
    {selected && !item && list.items && <p className="muted" role="status">{t("This job is unavailable.", "此任务暂不可用。")}</p>}
    {item && <AutomationDetail key={item.id} job={item} machineId={machineId} name={descriptions[item.id]?.name}
      revision={revision + refresh} actions={actions} refresh={refreshJobs} removed={() => { setSelected(""); refreshJobs() }} />}
    </>}
    {creating && <NewAutomation actions={actions} machines={machines ?? []} machineId={machineId} close={() => setCreating(false)}
      saved={() => { setCreating(false); setFilter("All"); setSearch(""); refreshJobs() }} />}
  </div></>
}

function JobState({ job }: { job: Job }) {
  const tone = job.state === "failed" || job.state === "auth_expired" ? "bad" : attentionStates.has(job.state) ? "pending"
    : activeStates.has(job.state) ? "good" : "neutral"
  return <span className={"state " + tone} data-state-value={job.state}><i aria-hidden="true" />
    {states[job.state] ? t(...states[job.state]) : label(job.state)}
    {job.state === "retrying" && !!job.attempt && ` (${job.attempt}/5)`}
  </span>
}

function AutomationDetail({ job, machineId, name, revision, actions, refresh, removed }: {
  job: Job; machineId?: string; name?: string; revision: number; actions: Actions; refresh: () => void; removed: () => void;
}) {
  const [tab, setTab] = useState<Tab>("Overview")
  const [renaming, setRenaming] = useState(false)
  const [customName, setCustomName] = useState("")
  const [saving, setSaving] = useState(false)
  const [nameError, setNameError] = useState<unknown>()
  const remote = useRemote<Description>(jobPath(job.id) + "/description", revision)
  const current = remote.data?.source_hash === (job.source_hash ?? "") ? remote.data : undefined
  const doc = current?.state === "ready" ? current.document : undefined
  const shownName = current?.name || doc?.name || name || job.name || entryName(job.entry_path)
  const [changing, setChanging] = useState(false)
  const [changeError, setChangeError] = useState<unknown>()
  async function update(action: "toggle" | "run") {
    if (changing) return
    setChanging(true)
    setChangeError(undefined)
    try {
      if (action === "toggle") {
        await actions.mutate<Job>(jobPath(job.id), { enabled: !job.enabled }, { method: "PATCH" })
      } else {
        const machine = await api.getMachine(job.machine_id)
        await actions.mutate(jobPath(job.id) + "/run", {}, { revision: machine.revision })
      }
      refresh()
    } catch (problem) { setChangeError(problem) } finally { setChanging(false) }
  }
  function remove() {
    actions.dialog({
      title: t("Delete automation"), description: friendlyText(shownName), destructive: true, submit: t("Delete"),
      act: async () => { await actions.mutate<Job>(jobPath(job.id), {}, { method: "DELETE" }); removed() },
    })
  }
  const saveName = async () => {
    setSaving(true)
    setNameError(undefined)
    try {
      await api.mutate(jobPath(job.id) + "/description/name", { name: customName.trim() }, { method: "PUT" })
      setRenaming(false)
      refresh()
    } catch (error) {
      setNameError(error)
    } finally {
      setSaving(false)
    }
  }
  return <Section title={friendlyText(shownName)} actions={<JobState job={job} />}>
    <div className={styles.detail}>
      <div className={styles.toolbar}>
        <div className={styles.tabs}>
          <Button size="sm" disabled={changing || job.enabled === false} onClick={() => void update("run")}>{t("Run now")}</Button>
          {job.enabled != null && <Button size="sm" disabled={changing} onClick={() => void update("toggle")}>{job.enabled ? t("Disable automation") : t("Enable automation")}</Button>}
        </div>
        <Button size="sm" variant="ghost" disabled={changing} onClick={remove}>{t("Delete automation")}</Button>
      </div>
      <Callout error={changeError} />
      <div className={styles.metadata}>
        <code>{friendlyText(job.entry_path)}</code>
        <span>{t("Generation", "版本")} {job.generation}</span>
        {job.attempt ? <span>{t(`Attempt ${job.attempt} of 5`, `第 ${job.attempt} 次尝试，共 5 次`)}</span> : null}
        {job.next_attempt_at && <span>{t("Next attempt", "下次重试")} {time(job.next_attempt_at)}</span>}
        {!machineId && <a href={machineHref(job.machine_id, "automations")}>{t("Open machine", "打开机器")} <ArrowUpRight size={13} /></a>}
      </div>
      <div className={styles.tabs} aria-label={t("Automation detail", "自动化详情")}>
        {tabs.map(([value, zh]) => <Button key={value} size="sm" variant={value === tab ? "secondary" : "ghost"}
          aria-pressed={value === tab} onClick={() => setTab(value)}>{t(value, zh)}</Button>)}
      </div>
      {job.error && <div role="alert" className="callout"><strong>{job.error_code || t("Job error", "任务错误")}</strong><span>{friendlyText(job.error)}</span></div>}
      <Callout error={remote.error} />
      {current?.truncated && <p className="muted" role="status">{t("Description input was truncated.", "用于生成说明的内容已截断。")}</p>}
      {current?.state === "pending" && <p className="muted" role="status">{t("Generating a description for this source revision…", "正在为当前代码版本生成说明…")}</p>}
      {(current?.state === "missing" || current?.state === "failed") && <p className="muted" role="status">
        {t("Description unavailable", "暂无说明")}{current.state === "failed" && current.reason && " · " + friendlyText(t(current.reason))}
      </p>}
      {tab === "Overview" && <>
        {(doc?.summary || doc?.overview || job.description) && <section className={styles.subsection} aria-label={t("Job purpose", "任务用途")}>
          {(doc?.summary || job.description) && <p>{doc?.summary || job.description}</p>}
          {doc?.overview && <p>{doc.overview}</p>}
        </section>}
        <Manifest registrations={job.registrations} schedule={job.schedule} explanation={doc?.trigger_explanation} />
        <div className={styles.metadata}>
          <span>{t("Last execution", "上次执行")} {time(job.last_run_at)}</span>
          <span>{t("Local bridge source", "本地桥接来源")} {job.source_binding === "unverified" ? t("Unverified", "未验证") : job.source_device_id ? t("Connected device", "已连接设备") : t("Unbound", "未绑定")}</span>
        </div>
        {renaming ? <form className={styles.rename} onSubmit={event => { event.preventDefault(); void saveName() }}>
          <label htmlFor="automation-display-name">{t("Display name", "显示名称")}</label>
          <input id="automation-display-name" value={customName} maxLength={100} onChange={event => setCustomName(event.target.value)} />
          <Button variant="primary" disabled={saving} type="submit">{t("Save", "保存")}</Button>
          <Button disabled={saving} onClick={() => setRenaming(false)}>{t("Cancel", "取消")}</Button>
        </form> : <Button size="sm" onClick={() => { setCustomName(current?.name ?? doc?.name ?? ""); setRenaming(true) }}>{t("Rename", "重命名")}</Button>}
        <Callout error={nameError} />
        <AutomationLogs job={job} />
      </>}
      {tab === "Behaviour" && <>
        {doc?.behaviour && <p>{doc.behaviour}</p>}
        <Manifest registrations={job.registrations} schedule={job.schedule} />
        <AutomationDeliveries id={job.id} revision={revision} />
        {doc?.nodes?.length ? <FlowGraph nodes={doc.nodes} edges={doc.edges ?? []} /> : null}
      </>}
      {tab === "Integrations" && <Bindings bindings={job.bindings} />}
      {tab === "Notes" && (doc?.notes ? <p>{doc.notes}</p> : <p className="muted">{t("No notes for this source revision.", "此代码版本暂无备注。")}</p>)}
    </div>
  </Section>
}

function Manifest({ registrations, schedule, explanation }: { registrations?: Registration[]; schedule?: string; explanation?: string }) {
  const showsSchedule = schedule && !registrations?.some(registration => registration.kind === "schedule")
  return <section className={styles.subsection} aria-label={t("When it runs", "触发条件")}>
    <h3>{t("When it runs", "触发条件")}</h3>
    {explanation && <p>{explanation}</p>}
    {showsSchedule && <p>{schedule === "manual" ? t("Manual trigger", "手动触发") : schedule + " UTC"}</p>}
    {!registrations?.length && !schedule && !explanation && <p className="muted">{t("No registrations reported.", "暂无触发器或定时计划。")}</p>}
    <ul className={styles.list}>
      {registrations?.map((registration, index) => <li key={registration.id || index}>
        <strong>{registration.kind === "schedule" ? t("Schedule", "定时计划") : t("Event", "事件")}</strong>
        {(registration.spec || registration.slug) && <code>{registration.spec || registration.slug}</code>}
        {registration.toolkit && <span>{registration.toolkit}{registration.alias && ` · ${registration.alias}`}</span>}
        {registration.next_at && <span>{t("Next", "下次执行")} {time(registration.next_at)}</span>}
        {registration.config != null && <details><summary>{t("Configuration", "配置")}</summary><Records value={registration.config} /></details>}
      </li>)}
    </ul>
  </section>
}

type Delivery = { id: string; event_id?: string; provider_log_id?: string; generation: number; state: string;
  reason?: string; received_at?: string; updated_at?: string }

function AutomationDeliveries({ id, revision }: { id: string; revision: number }) {
  const deliveries = useRemote<{ items: Delivery[] }>(jobPath(id) + "/deliveries", revision)
  return <div className={styles.subsection}>
    <h3>{t("Event deliveries", "事件投递")}</h3>
    <Callout error={deliveries.error} />
    {deliveries.data?.items.length === 0 && <p className="muted">{t("No event deliveries recorded.", "暂无投递记录。")}</p>}
    <ul className={styles.list}>
      {deliveries.data?.items.map(delivery => <li key={delivery.id}>
        <strong>{label(delivery.state)}</strong>
        {delivery.reason && <span>{friendlyText(delivery.reason)}</span>}
        <span>{t("Generation", "版本")} {delivery.generation}</span>
        {delivery.updated_at && <span>{time(delivery.updated_at)}</span>}
      </li>)}
    </ul>
  </div>
}

function authorizationURL(value?: string) {
  if (!value) return
  try {
    const address = new URL(value)
    if (address.protocol === "https:" && !address.username && !address.password) return address.href
  } catch {
    return
  }
}

function Bindings({ bindings }: { bindings?: Binding[] }) {
  return <div className={styles.subsection}>
    <h3>{t("Connection dependencies", "依赖的连接")}</h3>
    {!bindings?.length && <p className="muted">{t("No application connections reported.", "暂无应用连接。")}</p>}
    <ul className={styles.list}>{bindings?.map(binding => {
      const url = authorizationURL(binding.authorization_url)
      return <li key={binding.toolkit + "/" + (binding.alias ?? "")}>
        <strong>{binding.toolkit}</strong>
        <span>{binding.alias || t("Default account", "默认账户")}</span>
        {binding.status && <span>{label(binding.status)}</span>}
        {url && <a href={url} target="_blank" rel="noreferrer">{t("Authorize", "授权")} <ArrowUpRight size={13} /></a>}
      </li>
    })}</ul>
  </div>
}

type LogWindow = { text: string; next: number; gap?: boolean }
type LogResponse = { data_base64?: string; data?: string; next: number; gap?: boolean }

function AutomationLogs({ job }: { job: Job }) {
  const [stream, setStream] = useState("stdout")
  return <div className={styles.subsection}>
    <h3>{t("Logs", "日志")}</h3>
    <CommandPreview command={`pock run logs ${job.id} --follow`} displayCommand="pock run logs JOB --follow" />
    {job.task_id ? <>
      <label>{t("Stream", "日志流")} <select value={stream} onChange={event => setStream(event.target.value)}>
        <option value="stdout">stdout</option><option value="stderr">stderr</option>
      </select></label>
      <JobLogStream key={`${job.generation}:${job.task_id}:${stream}`} job={job} stream={stream} />
    </> : <p className="muted">{t("No task logs for this generation.", "此版本暂无任务日志。")}</p>}
  </div>
}

function JobLogStream({ job, stream }: { job: Job; stream: string }) {
  const [log, setLog] = useState<LogWindow>({ text: "", next: 0 })
  const [error, setError] = useState<unknown>()
  const [following, setFollowing] = useState(false)
  const [revision, setRevision] = useState(0)
  useEffect(() => {
    const abort = new AbortController()
    const decoder = new TextDecoder()
    let next = 0
    let timer: ReturnType<typeof setTimeout> | undefined
    setLog({ text: "", next: 0 })
    setError(undefined)
    async function read() {
      try {
        const query = new URLSearchParams({ stream, offset: String(next), generation: String(job.generation), task_id: job.task_id ?? "" })
        const value = await api.get<LogResponse>(jobPath(job.id) + "/logs?" + query, abort.signal)
        if (abort.signal.aborted) return
        const bytes = Uint8Array.from(atob(value.data_base64 ?? value.data ?? ""), char => char.charCodeAt(0))
        const text = decoder.decode(bytes, { stream: true })
        const advanced = value.next > next
        next = Math.max(value.next, next)
        setLog(previous => ({ text: (previous.text + text).slice(-65536), next, gap: previous.gap || value.gap }))
        setError(undefined)
        if (advanced && bytes.length === 65536) void read()
        else if (following) timer = setTimeout(read, 1000)
      } catch (error) {
        if (abort.signal.aborted) return
        setError(error)
        if (following) timer = setTimeout(read, 2000)
      }
    }
    void read()
    return () => { abort.abort(); clearTimeout(timer) }
  }, [job.id, job.task_id, job.generation, stream, following, revision])
  return <>
    <div className={styles.tabs}>
      <Button size="sm" onClick={() => setRevision(value => value + 1)}>{t("Reload logs", "重新加载日志")}</Button>
      <Button size="sm" aria-pressed={following} onClick={() => setFollowing(value => !value)}>{following ? t("Stop following", "暂停跟踪") : t("Follow", "跟踪日志")}</Button>
    </div>
    <Callout error={error} />
    {log.gap && <span className="muted">{t("Earlier log bytes are outside retention.", "较早的日志已超出保留期限。")}</span>}
    {log.text ? <pre className={styles.logs}>{log.text}</pre> : <p className="muted">{t("No output received.", "暂无输出。")}</p>}
  </>
}

function FlowGraph({ nodes, edges }: { nodes: Node[]; edges: { from: string; to: string }[] }) {
  const [zoom, setZoom] = useState(100)
  const [focus, setFocus] = useState<string>()
  const locations = new Map(nodes.map((node, index) => [node.id, { x: 20 + index % 3 * 240, y: 24 + Math.floor(index / 3) * 130 }]))
  const width = Math.min(nodes.length, 3) * 240
  const height = Math.ceil(nodes.length / 3) * 130
  const scale = zoom / 100
  return <div className={styles.subsection}>
    <h3>{t("Execution flow", "执行流程")}</h3>
    <div className={styles.tabs} aria-label={t("Diagram zoom", "流程图缩放")}>
      <Button size="icon" aria-label={t("Zoom out", "缩小")} disabled={zoom <= 50} onClick={() => setZoom(value => value - 25)}><ZoomOut size={16} /></Button>
      <Button size="sm" onClick={() => setZoom(100)} aria-label={t("Reset zoom", "重置缩放")}>{zoom}%</Button>
      <Button size="icon" aria-label={t("Zoom in", "放大")} disabled={zoom >= 200} onClick={() => setZoom(value => value + 25)}><ZoomIn size={16} /></Button>
    </div>
    <div className={styles.viewport} tabIndex={0} aria-label={t("Scrollable flow diagram", "可滚动的流程图")}>
      <div style={{ position: "relative", width: width * scale, height: height * scale }}>
        <div className={styles.graph} style={{ width, height, transform: `scale(${scale})` }}>
          {edges.map(({ from, to }, index) => {
            const a = locations.get(from)
            const b = locations.get(to)
            if (!a || !b || from === to) return null
            const dx = b.x - a.x
            const dy = b.y - a.y
            return <span key={index} className={styles.edge} aria-hidden="true" style={{
              left: a.x + 90, top: a.y + 27, width: Math.hypot(dx, dy), transform: `rotate(${Math.atan2(dy, dx)}rad)`,
            }} />
          })}
          {nodes.map(node => {
            const location = locations.get(node.id)!
            return <button type="button" key={node.id} className={styles.node}
              style={{ left: location.x, top: location.y }} aria-pressed={focus === node.id}
              onClick={() => setFocus(node.id)}>{node.label}</button>
          })}
        </div>
      </div>
    </div>
    {focus && <p aria-live="polite">{nodes.find(node => node.id === focus)?.description}</p>}
    <ul className="sr-only">{edges.map(({ from, to }, index) => <li key={index}>
      {nodes.find(node => node.id === from)?.label} {t("to", "到")} {nodes.find(node => node.id === to)?.label}
    </li>)}</ul>
  </div>
}
