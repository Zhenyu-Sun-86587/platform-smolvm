import { Activity, ArrowUpRight, ListChecks, RefreshCw, Search, ZoomIn, ZoomOut } from "lucide-react"
import { useEffect, useState } from "react"
import type { Machine } from "../../sdk/typescript/src/index"
import { api, segment, useCollection } from "./api"
import { Callout, Section, time, useRemote } from "./common"
import { machineHref } from "./routes"
import { Button, EmptyState, PageHeader, Skeleton } from "./ui"
import styles from "./automations.module.css"

type Binding = { toolkit: string; alias?: string; connection_id?: string; authorization_url?: string; status?: string }
type Registration = {
  id: string; kind: "schedule" | "trigger"; spec?: string; slug?: string; toolkit?: string; alias?: string;
  schema_hash?: string; config?: unknown; next_at?: string;
}
type Job = {
  id: string; machine_id: string; entry_path: string; generation: number; source_hash?: string; state: string;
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

const filters = ["All", "Active", "Needs attention"] as const
type Filter = typeof filters[number]
const tabs = ["Overview", "Behaviour", "Integrations", "Notes"] as const
type Tab = typeof tabs[number]
const activeStates = new Set(["running", "background", "retrying"])
const attentionStates = new Set(["blocked", "retrying", "failed"])
const states: Record<string, string> = {
  running: "Running", background: "Background", blocked: "Waiting for authorization", retrying: "Retrying",
  failed: "Failed", exited: "Exited", stopped: "Stopped", paused: "Paused",
}
const jobPath = (id: string) => "automations/" + segment(id)
const entryName = (entry: string) => entry.split("/").at(-1) || entry

export function AutomationsPage(props: { machines?: Machine[]; revision: number; machineId?: string; selectedId?: string }) {
  return <>
    {!props.machineId && <PageHeader title="Automations" icon={<ListChecks />} />}
    <AutomationJobs {...props} />
  </>
}

function AutomationJobs({ machines, revision, machineId, selectedId }: {
  machines?: Machine[]; revision: number; machineId?: string; selectedId?: string;
}) {
  const [refresh, setRefresh] = useState(0)
  const [filter, setFilter] = useState<Filter>("All")
  const [search, setSearch] = useState("")
  const [selected, setSelected] = useState(selectedId ?? "")
  const [descriptions, setDescriptions] = useState<Record<string, Summary>>({})
  const path = machineId ? "automations?" + new URLSearchParams({ machine_id: machineId }) : "automations"
  const list = useCollection<Job>(path, revision + refresh)
  const jobKeys = list.items?.map(job => job.id).join(",") ?? ""
  useEffect(() => setSelected(selectedId ?? ""), [selectedId, machineId])
  useEffect(() => {
    const id = setInterval(() => setRefresh(value => value + 1), 4000)
    return () => clearInterval(id)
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
  }, [jobKeys, revision, refresh])
  const machineNames = new Map(machines?.map(machine => [machine.machine_id, machine.name]))
  const query = search.trim().toLocaleLowerCase()
  const items = list.items?.filter(job => {
    if (filter === "Active" && !activeStates.has(job.state)) return false
    if (filter === "Needs attention" && !attentionStates.has(job.state)) return false
    return (job.entry_path + " " + (descriptions[job.id]?.name ?? "")).toLocaleLowerCase().includes(query)
  })
  const item = list.items?.find(job => job.id === selected)
  const refreshJobs = () => setRefresh(value => value + 1)
  return <div className={styles.page}>
    <Section title={machineId ? "Automations" : "Jobs"} actions={<Button onClick={refreshJobs}><RefreshCw size={14} />Refresh</Button>}>
      <div className={styles.toolbar}>
        <div className={styles.tabs} aria-label="Filter jobs">
          {filters.map(value => <Button key={value} size="sm" variant={value === filter ? "secondary" : "ghost"}
            aria-pressed={value === filter} onClick={() => setFilter(value)}>{value}</Button>)}
        </div>
        <label className={styles.search}><Search size={15} aria-hidden="true" />
          <input type="search" aria-label="Search automation names or paths" placeholder="Search names or paths"
            value={search} onChange={event => setSearch(event.target.value)} />
        </label>
      </div>
      <Callout error={list.error} />
      {!list.items && !list.error && <Skeleton className="h-24" />}
      {items?.length === 0 && <EmptyState icon={<Activity size={20} />}
        title={list.items?.length ? "No matching automations" : "No automations"}
        description={!list.items?.length ? "Register a schedule or event in a TypeScript run to create a job." : undefined} />}
      <div className={styles.jobs}>
        {items?.map(job => <button className={styles.job} type="button" key={job.id} aria-pressed={selected === job.id}
          onClick={() => setSelected(job.id)}>
          <div className={styles.jobTitle}>
            <strong>{descriptions[job.id]?.name || entryName(job.entry_path)}</strong>
            <JobState job={job} />
          </div>
          {descriptions[job.id]?.summary && <span>{descriptions[job.id].summary}</span>}
          <code>{job.entry_path}</code>
          <span className="muted">
            {!machineId && <>{machineNames.get(job.machine_id) ?? job.machine_id} · </>}
            {job.last_run_at ? <>Last run {time(job.last_run_at)}</> : "No recorded execution"}
          </span>
        </button>)}
      </div>
    </Section>
    {selected && !item && list.items && <p className="muted" role="status">This job is unavailable.</p>}
    {item && <AutomationDetail key={item.id} job={item} machineId={machineId} name={descriptions[item.id]?.name}
      revision={revision + refresh} refresh={refreshJobs} />}
  </div>
}

function JobState({ job }: { job: Job }) {
  const tone = job.state === "failed" ? "bad" : attentionStates.has(job.state) ? "pending"
    : activeStates.has(job.state) ? "good" : "neutral"
  return <span className={"state " + tone} data-state-value={job.state}><i aria-hidden="true" />
    {states[job.state] ?? job.state}
    {job.state === "retrying" && !!job.attempt && ` (${job.attempt}/5)`}
  </span>
}

function AutomationDetail({ job, machineId, name, revision, refresh }: {
  job: Job; machineId?: string; name?: string; revision: number; refresh: () => void;
}) {
  const [tab, setTab] = useState<Tab>("Overview")
  const [renaming, setRenaming] = useState(false)
  const [customName, setCustomName] = useState("")
  const [saving, setSaving] = useState(false)
  const [nameError, setNameError] = useState<unknown>()
  const remote = useRemote<Description>(jobPath(job.id) + "/description", revision)
  const current = remote.data?.source_hash === (job.source_hash ?? "") ? remote.data : undefined
  const doc = current?.state === "ready" ? current.document : undefined
  const shownName = current?.name || doc?.name || name || entryName(job.entry_path)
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
  return <Section title={shownName} actions={<JobState job={job} />}>
    <div className={styles.detail}>
      <div className={styles.metadata}>
        <code>{job.entry_path}</code>
        <span>Generation {job.generation}</span>
        {job.attempt ? <span>Attempt {job.attempt} of 5</span> : null}
        {job.next_attempt_at && <span>Next attempt {time(job.next_attempt_at)}</span>}
        {!machineId && <a href={machineHref(job.machine_id, "automations")}>Open machine <ArrowUpRight size={13} /></a>}
      </div>
      <div className={styles.tabs} aria-label="Automation detail">
        {tabs.map(value => <Button key={value} size="sm" variant={value === tab ? "secondary" : "ghost"}
          aria-pressed={value === tab} onClick={() => setTab(value)}>{value}</Button>)}
      </div>
      {job.error && <div role="alert" className="callout"><strong>{job.error_code || "Job error"}</strong><span>{job.error}</span></div>}
      <Callout error={remote.error} />
      {current?.truncated && <p className="muted" role="status">Description input was truncated.</p>}
      {current?.state === "pending" && <p className="muted" role="status">Generating a description for this source revision…</p>}
      {(current?.state === "missing" || current?.state === "failed") && <p className="muted" role="status">
        Description unavailable{current.reason ? ". " + current.reason : "."}
      </p>}
      {tab === "Overview" && <>
        {doc?.summary && <p>{doc.summary}</p>}
        {doc?.overview && <p>{doc.overview}</p>}
        <div className={styles.metadata}>
          <span>Last execution {time(job.last_run_at)}</span>
          <span>Local bridge source {job.source_binding === "unverified" ? "Unverified" : job.source_device_id ? <code>{job.source_device_id}</code> : "Unbound"}</span>
        </div>
        {renaming ? <form className={styles.rename} onSubmit={event => { event.preventDefault(); void saveName() }}>
          <label htmlFor="automation-display-name">Display name</label>
          <input id="automation-display-name" value={customName} maxLength={100} onChange={event => setCustomName(event.target.value)} />
          <Button variant="primary" disabled={saving} type="submit">Save</Button>
          <Button disabled={saving} onClick={() => setRenaming(false)}>Cancel</Button>
        </form> : <Button size="sm" onClick={() => { setCustomName(current?.name ?? doc?.name ?? ""); setRenaming(true) }}>Rename</Button>}
        <Callout error={nameError} />
        <Manifest registrations={job.registrations} />
        <AutomationLogs job={job} />
      </>}
      {tab === "Behaviour" && <>
        {doc?.behaviour && <p>{doc.behaviour}</p>}
        {doc?.trigger_explanation && <p>{doc.trigger_explanation}</p>}
        <Manifest registrations={job.registrations} />
        <AutomationDeliveries id={job.id} revision={revision} />
        {doc?.nodes?.length ? <FlowGraph nodes={doc.nodes} edges={doc.edges ?? []} /> : null}
      </>}
      {tab === "Integrations" && <Bindings bindings={job.bindings} />}
      {tab === "Notes" && (doc?.notes ? <p>{doc.notes}</p> : <p className="muted">No notes for this source revision.</p>)}
    </div>
  </Section>
}

function Manifest({ registrations }: { registrations?: Registration[] }) {
  return <div className={styles.subsection}>
    <h3>Registered triggers and schedules</h3>
    {!registrations?.length && <p className="muted">No registrations reported.</p>}
    <ul className={styles.list}>
      {registrations?.map((registration, index) => <li key={registration.id || index}>
        <strong>{registration.kind === "schedule" ? "Schedule" : "Event"}</strong>
        <code>{registration.spec || registration.slug || registration.id}</code>
        {registration.toolkit && <span>{registration.toolkit}{registration.alias && ` · ${registration.alias}`}</span>}
        {registration.next_at && <span>Next {time(registration.next_at)}</span>}
        {registration.config != null && <details><summary>Configuration</summary><pre>{JSON.stringify(registration.config, null, 2)}</pre></details>}
      </li>)}
    </ul>
  </div>
}

type Delivery = { id: string; event_id?: string; provider_log_id?: string; generation: number; state: string;
  reason?: string; received_at?: string; updated_at?: string }

function AutomationDeliveries({ id, revision }: { id: string; revision: number }) {
  const deliveries = useRemote<{ items: Delivery[] }>(jobPath(id) + "/deliveries", revision)
  return <div className={styles.subsection}>
    <h3>Event deliveries</h3>
    <Callout error={deliveries.error} />
    {deliveries.data?.items.length === 0 && <p className="muted">No event deliveries recorded.</p>}
    <ul className={styles.list}>
      {deliveries.data?.items.map(delivery => <li key={delivery.id}>
        <strong>{delivery.state}</strong>
        {delivery.reason && <span>{delivery.reason}</span>}
        <code>{delivery.event_id || delivery.id}</code>
        <span>Generation {delivery.generation}</span>
        {delivery.updated_at && <span>{time(delivery.updated_at)}</span>}
        {delivery.provider_log_id && <span>Provider log <code>{delivery.provider_log_id}</code></span>}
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
    <h3>Connection dependencies</h3>
    {!bindings?.length && <p className="muted">No application connections reported.</p>}
    <ul className={styles.list}>{bindings?.map(binding => {
      const url = authorizationURL(binding.authorization_url)
      return <li key={binding.toolkit + "/" + (binding.alias ?? "")}>
        <strong>{binding.toolkit}</strong>
        <span>{binding.alias || "Default account"}</span>
        {binding.status && <span>{binding.status}</span>}
        {binding.connection_id && <code>{binding.connection_id}</code>}
        {url && <a href={url} target="_blank" rel="noreferrer">Authorize <ArrowUpRight size={13} /></a>}
      </li>
    })}</ul>
  </div>
}

type LogWindow = { text: string; next: number; gap?: boolean }
type LogResponse = { data_base64?: string; data?: string; next: number; gap?: boolean }

function AutomationLogs({ job }: { job: Job }) {
  const [stream, setStream] = useState("stdout")
  return <div className={styles.subsection}>
    <h3>Logs</h3>
    <code>sandboxctl run logs {job.id} --follow</code>
    {job.task_id ? <>
      <label>Stream <select value={stream} onChange={event => setStream(event.target.value)}>
        <option value="stdout">stdout</option><option value="stderr">stderr</option>
      </select></label>
      <JobLogStream key={`${job.generation}:${job.task_id}:${stream}`} job={job} stream={stream} />
    </> : <p className="muted">No task logs for this generation.</p>}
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
      <Button size="sm" onClick={() => setRevision(value => value + 1)}>Reload logs</Button>
      <Button size="sm" aria-pressed={following} onClick={() => setFollowing(value => !value)}>{following ? "Stop following" : "Follow"}</Button>
    </div>
    <Callout error={error} />
    {log.gap && <span className="muted">Earlier log bytes are outside retention.</span>}
    {log.text ? <pre className={styles.logs}>{log.text}</pre> : <p className="muted">No output received.</p>}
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
    <h3>Execution flow</h3>
    <div className={styles.tabs} aria-label="Diagram zoom">
      <Button size="icon" aria-label="Zoom out" disabled={zoom <= 50} onClick={() => setZoom(value => value - 25)}><ZoomOut size={16} /></Button>
      <Button size="sm" onClick={() => setZoom(100)} aria-label="Reset zoom">{zoom}%</Button>
      <Button size="icon" aria-label="Zoom in" disabled={zoom >= 200} onClick={() => setZoom(value => value + 25)}><ZoomIn size={16} /></Button>
    </div>
    <div className={styles.viewport} tabIndex={0} aria-label="Scrollable flow diagram">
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
      {nodes.find(node => node.id === from)?.label} to {nodes.find(node => node.id === to)?.label}
    </li>)}</ul>
  </div>
}
