import { Bot, RefreshCw } from "lucide-react"
import { useEffect, useState } from "react"
import type { Machine } from "../../sdk/typescript/src/index"
import { AgentSessionsResource } from "../../sdk/typescript/src/agent-sessions"
import type { AgentEvent, AgentRunSummary, AgentSession } from "../../sdk/typescript/src/agent-sessions"
import { api, useCollection } from "./api"
import { Callout, label, Section, State, useRemote } from "./common"
import { machineHref } from "./routes"
import { Button, PageHeader, Skeleton } from "./ui"

const agents = new AgentSessionsResource(api)
const date = (value?: string) => value ? new Date(value).toLocaleString() : "—"
const active = (session: AgentSession) => session.state !== "not_adopted"

export function AgentsPage({ machines, revision }: { machines?: Machine[]; revision: number }) {
  const [machine, setMachine] = useState("")
  return <>
    <PageHeader title="Agents" icon={<Bot />} />
    <label className="field"><span>Machine</span>
      <select value={machine} onChange={event => setMachine(event.target.value)}>
        <option value="">All machines</option>
        {machines?.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
      </select>
    </label>
    {machine ? <MachineAgentSessions key={machine} machineId={machine} revision={revision} />
      : <AgentRuns revision={revision} />}
  </>
}

export function MachineAgentSessions({ machineId, revision }: { machineId: string; revision: number }) {
  const [refresh, setRefresh] = useState(0)
  const [selected, setSelected] = useState("")
  const list = useCollection<AgentSession>(`machines/${encodeURIComponent(machineId)}/agents`, revision + refresh)
  useEffect(() => {
    const timer = setInterval(() => setRefresh(value => value + 1), 4000)
    return () => clearInterval(timer)
  }, [])
  const selectedSession = list.items?.find(item => item.session_id === selected)
  return <>
    <Section title="Agent sessions" actions={<Button onClick={() => setRefresh(value => value + 1)}>
      <RefreshCw size={14} /> Refresh
    </Button>}>
      <Callout error={list.error} />
      {!list.items && !list.error && <Skeleton className="h-24" />}
      {list.items?.length === 0 && <p className="empty">No Agent Sessions on this machine.</p>}
      <div className="rows">{list.items?.map(item => <div className="row" key={item.session_id}>
        <strong>{[item.harness, item.model].filter(Boolean).join(" · ")}</strong>
        <State value={item.state} />
        <code>{active(item) ? item.session_id : item.task_id}</code>
        {!active(item) && <span>Inherited from {item.source_machine_id}</span>}
        {active(item) && <Button variant="secondary" aria-pressed={item.session_id === selected}
          onClick={() => setSelected(item.session_id)}>Observe</Button>}
      </div>)}</div>
    </Section>
    {selectedSession && active(selectedSession) && <AgentObservation key={selected} session={selectedSession} />}
    <AgentRuns machine={machineId} revision={revision + refresh} />
  </>
}

function AgentRuns({ machine, revision }: { machine?: string; revision: number }) {
  const path = machine ? "agent-runs?" + new URLSearchParams({ machine_id: machine }) : "agent-runs"
  const runs = useCollection<AgentRunSummary>(path, revision)
  return <Section title="Completed runs">
    <Callout error={runs.error} />
    {!runs.items && !runs.error && <Skeleton className="h-24" />}
    {runs.items?.length === 0 && <p className="empty">No completed runs in the last 30 days.</p>}
    <div className="rows">{runs.items?.map(item => <div className="row" key={item.summary_id}>
      <a href={machineHref(item.machine_id, "agents")}>{[item.harness, item.model].filter(Boolean).join(" · ")}</a>
      <State value={item.finish_reason} />
      <span>{date(item.finished_at)}</span>
      <span>{Math.round((item.duration_ms ?? 0) / 1000)} s</span>
      {item.usage && <span>{Object.entries(item.usage).map(([key, value]) => `${label(key)} ${value}`).join(" · ")}</span>}
      {item.has_error && <span>Adapter reported an error</span>}
    </div>)}</div>
  </Section>
}

function AgentObservation({ session }: { session: AgentSession }) {
  const [events, setEvents] = useState<AgentEvent[]>([])
  const [after, setAfter] = useState(0)
  const [gap, setGap] = useState<number>()
  const [error, setError] = useState<unknown>()
  const [revision, setRevision] = useState(0)
  const latest = useRemote<AgentSession>(`agents/${encodeURIComponent(session.session_id)}`, revision + (session.last_seq ?? 0))
  const item = latest.data && (latest.data.last_seq ?? 0) >= (session.last_seq ?? 0) ? latest.data : session
  useEffect(() => {
    const abort = new AbortController()
    setError(undefined)
    const observe = async () => {
      try {
        for await (const event of agents.events(session.session_id, {
          afterSeq: after, signal: abort.signal, onGap: setGap,
        })) {
          setEvents(previous => previous.at(-1)?.seq === event.seq ? previous : [...previous.slice(-299), event])
        }
      } catch (error) {
        if (!abort.signal.aborted) setError(error)
      }
    }
    void observe()
    return () => abort.abort()
  }, [session.session_id, after, revision])
  const resume = () => {
    setAfter(events.at(-1)?.seq ?? gap ?? 0)
    setRevision(value => value + 1)
  }
  return <Section title="Session observation">
    <div className="row">
      <State value={item.state} />
      <span>{item.queued ?? 0} queued · {item.background_count ?? 0} background</span>
      <span>Local bridge source {item.source_device_id ? <code>{item.source_device_id}</code> : "Unbound"}</span>
      {item.close_when_done && <span>Closing when work completes</span>}
      <span>Updated {date(item.updated_at)}</span>
      {item.error_code && <strong>{label(item.error_code)}</strong>}
    </div>
    {item.vm_capture_id && <div className="row"><span>VM capture observed by</span><code>{item.vm_capture_id}{item.vm_captured_at && ` · ${date(item.vm_captured_at)}`}</code></div>}
    {item.source_session_id && <div className="row"><span>Conversation boundary</span>
      {item.boundary ? <code>{item.boundary.provider_turn_id} · {date(item.boundary.completed_at)}</code> : <span>Empty conversation</span>}
    </div>}
    {item.rex_session_id && <div className="row">
      <a href={machineHref(item.machine_id, "terminal")}>Guest terminal sessions</a>
      <code>rex --autostart=false api call --session {item.rex_session_id} session.view</code>
    </div>}
    {item.rex_error && <p className="muted">Rex attachment is unavailable.</p>}
    <Callout error={latest.error} />
    <Callout error={error} />
    {error != null && <Button onClick={resume}>Resume events</Button>}
    {gap !== undefined && <p role="status">Retained events resume after sequence {gap}.</p>}
    {events.length === 0 && !error && <p className="empty">Waiting for Session events.</p>}
    <div className="rows">{events.map(event => <details className="row" key={event.seq}>
      <summary>{label(event.type)} · {date(event.time)}{event.turn_id && ` · ${event.turn_id}`}</summary>
      {event.payload != null && <pre className="record">{JSON.stringify(event.payload, null, 2)}</pre>}
    </details>)}</div>
  </Section>
}
