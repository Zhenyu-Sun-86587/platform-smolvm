import { Bot, GitFork, Play, RefreshCw, Send, Square, XCircle } from "lucide-react"
import { useEffect, useState } from "react"
import type { FormEvent } from "react"
import type { Machine } from "../../sdk/typescript/src/index"
import { AgentSessionsResource } from "../../sdk/typescript/src/agent-sessions"
import type { AgentEvent, AgentRunSummary, AgentSession, HarnessDescriptor } from "../../sdk/typescript/src/agent-sessions"
import { api, useCollection } from "./api"
import { Callout, label, Section, State, useRemote } from "./common"
import { machineHref } from "./routes"
import { Button, Modal, PageHeader, Skeleton } from "./ui"

const agents = new AgentSessionsResource(api)
const date = (value?: string) => value ? new Date(value).toLocaleString() : "—"
const active = (session: AgentSession) => session.state !== "not_adopted"

export function AgentsPage({ machines, revision }: { machines?: Machine[]; revision: number }) {
  const [machine, setMachine] = useState("")
  return <>
    <PageHeader title="Agents" icon={<Bot />} description="Start, message, interrupt, and fork coding agent sessions across your machines." />
    <label className="field"><span>Machine</span>
      <select value={machine} onChange={event => setMachine(event.target.value)}>
        <option value="">All machines</option>
        {machines?.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
      </select>
    </label>
    {machine ? <MachineAgentSessions key={machine} machineId={machine} machines={machines} revision={revision} />
      : <AgentRuns revision={revision} />}
  </>
}

export function MachineAgentSessions({ machineId, machines, revision }: { machineId: string; machines?: Machine[]; revision: number }) {
  const [refresh, setRefresh] = useState(0)
  const [selected, setSelected] = useState("")
  const [startOpen, setStartOpen] = useState(false)
  const list = useCollection<AgentSession>(`machines/${encodeURIComponent(machineId)}/agents`, revision + refresh)
  const harnesses = useRemote<{ items: HarnessDescriptor[] }>(`machines/${encodeURIComponent(machineId)}/agent-harnesses`, revision + refresh)
  useEffect(() => {
    const timer = setInterval(() => setRefresh(value => value + 1), 4000)
    return () => clearInterval(timer)
  }, [])
  const selectedSession = list.items?.find(item => item.session_id === selected) ?? list.items?.find(active)
  return <>
    <Section title="Agent sessions" actions={<>
      <Button variant="primary" onClick={() => setStartOpen(true)}><Play size={14} /> New session</Button>
      <Button onClick={() => setRefresh(value => value + 1)}><RefreshCw size={14} /> Refresh</Button>
    </>}>
      <Callout error={list.error} />
      {!list.items && !list.error && <Skeleton className="h-24" />}
      {list.items?.length === 0 && <p className="empty">No Agent Sessions on this machine. Start a new session to run Claude Code, Codex, or Antigravity.</p>}
      <div className="rows">{list.items?.map(item => <div className="row" key={item.session_id}>
        <strong>{[item.harness, item.model].filter(Boolean).join(" · ")}</strong>
        <State value={item.state} />
        <code>{active(item) ? item.session_id : item.task_id}</code>
        {!active(item) && <span>Inherited from {item.source_machine_id}</span>}
        {active(item) && <Button variant="secondary" aria-pressed={item.session_id === selectedSession?.session_id}
          onClick={() => setSelected(item.session_id)}>Observe</Button>}
      </div>)}</div>
    </Section>
    {selectedSession && active(selectedSession) && (
      <AgentObservation key={selectedSession.session_id} session={selectedSession} machines={machines}
        onChanged={() => setRefresh(value => value + 1)} />
    )}
    <AgentRuns machine={machineId} revision={revision + refresh} />
    <StartAgentSessionModal open={startOpen} onOpenChange={setStartOpen} machineId={machineId}
      harnesses={harnesses.data?.items} harnessesError={harnesses.error}
      onStarted={sessionId => {
        setStartOpen(false)
        if (sessionId) setSelected(sessionId)
        setRefresh(value => value + 1)
      }} />
  </>
}

function StartAgentSessionModal({ open, onOpenChange, machineId, harnesses, harnessesError, onStarted }: {
  open: boolean
  onOpenChange: (open: boolean) => void
  machineId: string
  harnesses?: HarnessDescriptor[]
  harnessesError?: unknown
  onStarted: (sessionId?: string) => void
}) {
  const available = (harnesses ?? []).filter(item => item.available)
  const [harness, setHarness] = useState("")
  const [model, setModel] = useState("")
  const [cwd, setCwd] = useState("/workspace")
  const [instructions, setInstructions] = useState("")
  const [prompt, setPrompt] = useState("")
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>()

  const chosenHarness = harness || available[0]?.harness || harnesses?.[0]?.harness || ""

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy || !chosenHarness.trim()) return
    setBusy(true)
    setError(undefined)
    try {
      const requestId = crypto.randomUUID()
      const op = await agents.start(machineId, {
        harness: chosenHarness.trim(),
        ...(model.trim() ? { model: model.trim() } : {}),
        ...(cwd.trim() ? { cwd: cwd.trim() } : {}),
        ...(instructions.trim() ? { instructions: instructions.trim() } : {}),
        request_id: requestId,
      })
      let sessionId: string | undefined
      try {
        const created = await agents.byRequest(machineId, requestId)
        sessionId = created.session_id
        if (prompt.trim()) {
          await agents.send(sessionId, { input: prompt.trim(), when: "now" })
        }
      } catch {
        // Session may still be starting asynchronously; operation link/refresh will surface it.
      }
      void op
      setPrompt("")
      onStarted(sessionId)
    } catch (err) {
      setError(err)
    } finally {
      setBusy(false)
    }
  }

  return <Modal open={open} onOpenChange={next => { if (!busy) onOpenChange(next) }} busy={busy} size="md"
    title="Start agent session"
    description="Launch an interactive coding agent inside this machine."
    footer={<>
      <Button variant="ghost" onClick={() => onOpenChange(false)} disabled={busy}>Cancel</Button>
      <Button variant="primary" type="submit" form="start-agent-session-form" disabled={busy || !chosenHarness.trim()}>
        {busy ? "Starting…" : "Start session"}
      </Button>
    </>}>
    <form id="start-agent-session-form" className="stack" onSubmit={submit}>
      <Callout error={harnessesError} />
      {harnesses && harnesses.length > 0 ? <label className="field">
        <span>Harness</span>
        <select value={chosenHarness} disabled={busy} onChange={event => setHarness(event.target.value)}>
          {harnesses.map(item => (
            <option key={item.harness} value={item.harness} disabled={!item.available}>
              {item.harness}{item.installed_version ? ` (${item.installed_version})` : ""}{!item.available ? ` · ${item.reason || "unavailable"}` : ""}
            </option>
          ))}
        </select>
      </label> : <label className="field">
        <span>Harness</span>
        <input value={harness} placeholder="claude-code / codex / antigravity" required disabled={busy}
          onChange={event => setHarness(event.target.value)} />
      </label>}
      <div className="row" style={{ gap: 10 }}>
        <label className="field" style={{ flex: 1 }}>
          <span>Model (optional)</span>
          <input value={model} placeholder="default" disabled={busy} onChange={event => setModel(event.target.value)} />
        </label>
        <label className="field" style={{ flex: 1 }}>
          <span>Working directory</span>
          <input value={cwd} placeholder="/workspace" disabled={busy} onChange={event => setCwd(event.target.value)} />
        </label>
      </div>
      <label className="field">
        <span>Initial prompt (optional)</span>
        <textarea rows={3} value={prompt} disabled={busy} placeholder="Describe the task to send as soon as the session starts…"
          onChange={event => setPrompt(event.target.value)} />
      </label>
      <details className="disclosure">
        <summary>System instructions (optional)</summary>
        <label className="field" style={{ paddingTop: 8 }}>
          <span>Instructions</span>
          <textarea rows={2} value={instructions} disabled={busy} placeholder="Additional harness instructions…"
            onChange={event => setInstructions(event.target.value)} />
        </label>
      </details>
      <Callout error={error} />
    </form>
  </Modal>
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

function AgentObservation({ session, machines, onChanged }: {
  session: AgentSession
  machines?: Machine[]
  onChanged: () => void
}) {
  const [events, setEvents] = useState<AgentEvent[]>([])
  const [after, setAfter] = useState(0)
  const [gap, setGap] = useState<number>()
  const [error, setError] = useState<unknown>()
  const [actionError, setActionError] = useState<unknown>()
  const [revision, setRevision] = useState(0)
  const [messageInput, setMessageInput] = useState("")
  const [when, setWhen] = useState<"now" | "next">("now")
  const [sending, setSending] = useState(false)
  const [busyAction, setBusyAction] = useState<"" | "interrupt" | "close" | "branch">("")
  const [branchOpen, setBranchOpen] = useState(false)
  const [branchMachine, setBranchMachine] = useState("")
  const [branchOpId, setBranchOpId] = useState(session.fork_operation_id ?? "")

  const latest = useRemote<AgentSession>(`agents/${encodeURIComponent(session.session_id)}`, revision + (session.last_seq ?? 0))
  const item = latest.data && (latest.data.last_seq ?? 0) >= (session.last_seq ?? 0) ? latest.data : session
  const closed = item.state === "closed" || item.state === "failed"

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

  async function sendMessage(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (sending || closed || !messageInput.trim()) return
    setSending(true)
    setActionError(undefined)
    try {
      await agents.send(item.session_id, { input: messageInput.trim(), when })
      setMessageInput("")
      setRevision(value => value + 1)
      onChanged()
    } catch (err) {
      setActionError(err)
    } finally {
      setSending(false)
    }
  }

  async function interruptTurn() {
    if (!item.active_turn_id || busyAction) return
    setBusyAction("interrupt")
    setActionError(undefined)
    try {
      await agents.interrupt(item.session_id, { turn_id: item.active_turn_id })
      setRevision(value => value + 1)
      onChanged()
    } catch (err) {
      setActionError(err)
    } finally {
      setBusyAction("")
    }
  }

  async function closeSession() {
    if (closed || busyAction) return
    setBusyAction("close")
    setActionError(undefined)
    try {
      await agents.close(item.session_id, false)
      setRevision(value => value + 1)
      onChanged()
    } catch (err) {
      setActionError(err)
    } finally {
      setBusyAction("")
    }
  }

  async function branchSession(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busyAction || !branchMachine || !branchOpId.trim()) return
    setBusyAction("branch")
    setActionError(undefined)
    try {
      await agents.branch(branchMachine, branchOpId.trim(), item.session_id, {
        harness: item.harness,
        ...(item.model ? { model: item.model } : {}),
        ...(item.cwd ? { cwd: item.cwd } : {}),
      })
      setBranchOpen(false)
      onChanged()
    } catch (err) {
      setActionError(err)
    } finally {
      setBusyAction("")
    }
  }

  return <Section title="Session console" actions={<>
    {item.active_turn_id && !closed && (
      <Button variant="secondary" disabled={Boolean(busyAction)} onClick={() => void interruptTurn()}>
        <Square size={13} /> {busyAction === "interrupt" ? "Interrupting…" : "Interrupt"}
      </Button>
    )}
    <Button variant="secondary" disabled={Boolean(busyAction)} onClick={() => setBranchOpen(true)}>
      <GitFork size={13} /> Branch
    </Button>
    {!closed && (
      <Button variant="danger" disabled={Boolean(busyAction)} onClick={() => void closeSession()}>
        <XCircle size={13} /> {busyAction === "close" ? "Closing…" : "Close"}
      </Button>
    )}
  </>}>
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
    <Callout error={actionError} />
    <Callout error={error} />
    {!closed && <form className="stack" style={{ marginBlock: 12 }} onSubmit={sendMessage}>
      <label className="field">
        <span>Send message</span>
        <textarea rows={2} value={messageInput} disabled={sending} placeholder="Ask a follow-up question or issue an instruction…"
          onChange={event => setMessageInput(event.target.value)} />
      </label>
      <div className="row" style={{ gap: 8 }}>
        <select aria-label="Delivery timing" value={when} disabled={sending} onChange={event => setWhen(event.target.value as "now" | "next")}>
          <option value="now">Deliver now</option>
          <option value="next">Queue after current turn</option>
        </select>
        <Button variant="primary" type="submit" disabled={sending || !messageInput.trim()}>
          <Send size={13} /> {sending ? "Sending…" : "Send"}
        </Button>
      </div>
    </form>}
    {error != null && <Button onClick={resume}>Resume events</Button>}
    {gap !== undefined && <p role="status">Retained events resume after sequence {gap}.</p>}
    {events.length === 0 && !error && <p className="empty">Waiting for Session events.</p>}
    <div className="rows">{events.map(event => <details className="row" key={event.seq}>
      <summary>{label(event.type)} · {date(event.time)}{event.turn_id && ` · ${event.turn_id}`}</summary>
      {event.payload != null && <pre className="record">{JSON.stringify(event.payload, null, 2)}</pre>}
    </details>)}</div>
    <Modal open={branchOpen} onOpenChange={next => { if (!busyAction) setBranchOpen(next) }} size="sm"
      title="Branch agent session"
      description="Continue this conversation boundary on a forked target machine."
      footer={<>
        <Button variant="ghost" onClick={() => setBranchOpen(false)} disabled={Boolean(busyAction)}>Cancel</Button>
        <Button variant="primary" type="submit" form="branch-agent-session-form" disabled={Boolean(busyAction) || !branchMachine || !branchOpId.trim()}>
          {busyAction === "branch" ? "Branching…" : "Start branch"}
        </Button>
      </>}>
      <form id="branch-agent-session-form" className="stack" onSubmit={branchSession}>
        <label className="field">
          <span>Target machine</span>
          {machines && machines.length > 0 ? <select value={branchMachine} required onChange={event => setBranchMachine(event.target.value)}>
            <option value="">Select forked machine…</option>
            {machines.filter(m => m.machine_id !== item.machine_id).map(m => (
              <option key={m.machine_id} value={m.machine_id}>{m.name} ({m.machine_id})</option>
            ))}
          </select> : <input value={branchMachine} required placeholder="m_..." onChange={event => setBranchMachine(event.target.value)} />}
        </label>
        <label className="field">
          <span>Fork operation ID</span>
          <input value={branchOpId} required placeholder="op_..." onChange={event => setBranchOpId(event.target.value)} />
        </label>
      </form>
    </Modal>
  </Section>
}
