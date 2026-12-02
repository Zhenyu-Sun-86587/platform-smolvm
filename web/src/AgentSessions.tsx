import { locale, t } from "./i18n"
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
const date = (value?: string) => value ? new Date(value).toLocaleString(locale()) : "—"
const active = (session: AgentSession) => session.state !== "not_adopted"

export function AgentsPage({ machines, revision }: { machines?: Machine[]; revision: number }) {
  const [machine, setMachine] = useState("")
  return <>
    <PageHeader title={t("Agents", "智能体")} icon={<Bot />} description={t("Start, message, interrupt, and fork coding agent sessions across your machines.", "在机器上启动编程智能体、发送消息、中断任务或创建会话分支。")} />
    <label className="field"><span>{t("Machine", "机器")}</span>
      <select value={machine} onChange={event => setMachine(event.target.value)}>
        <option value="">{t("All machines", "全部机器")}</option>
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
    <Section title={t("Agent sessions", "智能体会话")} actions={<>
      <Button variant="primary" onClick={() => setStartOpen(true)}><Play size={14} /> {t("New session", "新建会话")}</Button>
      <Button onClick={() => setRefresh(value => value + 1)}><RefreshCw size={14} /> {t("Refresh", "刷新")}</Button>
    </>}>
      <Callout error={list.error} />
      {!list.items && !list.error && <Skeleton className="h-24" />}
      {list.items?.length === 0 && <p className="empty">{t("No Agent Sessions on this machine. Start a new session to run Claude Code, Codex, or Antigravity.", "这台机器暂无智能体会话。新建会话即可运行 Claude Code、Codex 或 Antigravity。")}</p>}
      <div className="rows">{list.items?.map(item => <div className="row" key={item.session_id}>
        <strong>{[item.harness, item.model].filter(Boolean).join(" · ")}</strong>
        <State value={item.state} />
        <code>{active(item) ? item.session_id : item.task_id}</code>
        {!active(item) && <span>{t("Inherited from", "继承自")} {item.source_machine_id}</span>}
        {active(item) && <Button variant="secondary" aria-pressed={item.session_id === selectedSession?.session_id}
          onClick={() => setSelected(item.session_id)}>{t("Observe", "查看会话")}</Button>}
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
    title={t("Start agent session", "启动智能体会话")}
    description={t("Launch an interactive coding agent inside this machine.", "在这台机器中启动交互式编程智能体。")}
    footer={<>
      <Button variant="ghost" onClick={() => onOpenChange(false)} disabled={busy}>{t("Cancel", "取消")}</Button>
      <Button variant="primary" type="submit" form="start-agent-session-form" disabled={busy || !chosenHarness.trim()}>
        {busy ? t("Starting…", "正在启动…") : t("Start session", "启动会话")}
      </Button>
    </>}>
    <form id="start-agent-session-form" className="stack" onSubmit={submit}>
      <Callout error={harnessesError} />
      {harnesses && harnesses.length > 0 ? <label className="field">
        <span>{t("Harness", "智能体工具")}</span>
        <select value={chosenHarness} disabled={busy} onChange={event => setHarness(event.target.value)}>
          {harnesses.map(item => (
            <option key={item.harness} value={item.harness} disabled={!item.available}>
              {item.harness}{item.installed_version ? ` (${item.installed_version})` : ""}{!item.available ? ` · ${item.reason || t("unavailable", "不可用")}` : ""}
            </option>
          ))}
        </select>
      </label> : <label className="field">
        <span>{t("Harness", "智能体工具")}</span>
        <input value={harness} placeholder="claude-code / codex / antigravity" required disabled={busy}
          onChange={event => setHarness(event.target.value)} />
      </label>}
      <div className="row" style={{ gap: 10 }}>
        <label className="field" style={{ flex: 1 }}>
          <span>{t("Model (optional)", "模型（选填）")}</span>
          <input value={model} placeholder={t("default", "默认")} disabled={busy} onChange={event => setModel(event.target.value)} />
        </label>
        <label className="field" style={{ flex: 1 }}>
          <span>{t("Working directory", "工作目录")}</span>
          <input value={cwd} placeholder="/workspace" disabled={busy} onChange={event => setCwd(event.target.value)} />
        </label>
      </div>
      <label className="field">
        <span>{t("Initial prompt (optional)", "初始指令（选填）")}</span>
        <textarea rows={3} value={prompt} disabled={busy} placeholder={t("Describe the task to send as soon as the session starts…", "输入任务，会话启动后将自动发送…")}
          onChange={event => setPrompt(event.target.value)} />
      </label>
      <details className="disclosure">
        <summary>{t("System instructions (optional)", "系统指令（选填）")}</summary>
        <label className="field" style={{ paddingTop: 8 }}>
          <span>{t("Instructions", "指令")}</span>
          <textarea rows={2} value={instructions} disabled={busy} placeholder={t("Additional harness instructions…", "输入智能体工具的补充指令…")}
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
  return <Section title={t("Completed runs", "已完成的运行")}>
    <Callout error={runs.error} />
    {!runs.items && !runs.error && <Skeleton className="h-24" />}
    {runs.items?.length === 0 && <p className="empty">{t("No completed runs in the last 30 days.", "最近 30 天暂无已完成的运行。")}</p>}
    <div className="rows">{runs.items?.map(item => <div className="row" key={item.summary_id}>
      <a href={machineHref(item.machine_id, "agents")}>{[item.harness, item.model].filter(Boolean).join(" · ")}</a>
      <State value={item.finish_reason} />
      <span>{date(item.finished_at)}</span>
      <span>{Math.round((item.duration_ms ?? 0) / 1000)} {t("s", "秒")}</span>
      {item.usage && <span>{Object.entries(item.usage).map(([key, value]) => `${label(key)} ${value}`).join(" · ")}</span>}
      {item.has_error && <span>{t("Adapter reported an error", "适配器报告了错误")}</span>}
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

  return <Section title={t("Session console", "会话控制台")} actions={<>
    {item.active_turn_id && !closed && (
      <Button variant="secondary" disabled={Boolean(busyAction)} onClick={() => void interruptTurn()}>
        <Square size={13} /> {busyAction === "interrupt" ? t("Interrupting…", "正在中断…") : t("Interrupt", "中断")}
      </Button>
    )}
    <Button variant="secondary" disabled={Boolean(busyAction)} onClick={() => setBranchOpen(true)}>
      <GitFork size={13} /> {t("Branch", "创建分支")}
    </Button>
    {!closed && (
      <Button variant="danger" disabled={Boolean(busyAction)} onClick={() => void closeSession()}>
        <XCircle size={13} /> {busyAction === "close" ? t("Closing…", "正在关闭…") : t("Close", "关闭")}
      </Button>
    )}
  </>}>
    <div className="row">
      <State value={item.state} />
      <span>{t(`${item.queued ?? 0} queued · ${item.background_count ?? 0} background`, `${item.queued ?? 0} 个排队中 · ${item.background_count ?? 0} 个后台运行`)}</span>
      <span>{t("Local bridge source", "本地桥接来源")} {item.source_device_id ? <code>{item.source_device_id}</code> : t("Unbound", "未绑定")}</span>
      {item.close_when_done && <span>{t("Closing when work completes", "任务完成后将关闭")}</span>}
      <span>{t("Updated", "更新于")} {date(item.updated_at)}</span>
      {item.error_code && <strong>{label(item.error_code)}</strong>}
    </div>
    {item.vm_capture_id && <div className="row"><span>{t("VM capture observed by", "虚拟机捕获记录")}</span><code>{item.vm_capture_id}{item.vm_captured_at && ` · ${date(item.vm_captured_at)}`}</code></div>}
    {item.source_session_id && <div className="row"><span>{t("Conversation boundary", "对话分叉点")}</span>
      {item.boundary ? <code>{item.boundary.provider_turn_id} · {date(item.boundary.completed_at)}</code> : <span>{t("Empty conversation", "空对话")}</span>}
    </div>}
    {item.rex_session_id && <div className="row">
      <a href={machineHref(item.machine_id, "terminal")}>{t("Guest terminal sessions", "客户机终端会话")}</a>
      <code>rex --autostart=false api call --session {item.rex_session_id} session.view</code>
    </div>}
    {item.rex_error && <p className="muted">{t("Rex attachment is unavailable.", "暂时无法连接 Rex。")}</p>}
    <Callout error={latest.error} />
    <Callout error={actionError} />
    <Callout error={error} />
    {!closed && <form className="stack" style={{ marginBlock: 12 }} onSubmit={sendMessage}>
      <label className="field">
        <span>{t("Send message", "发送消息")}</span>
        <textarea rows={2} value={messageInput} disabled={sending} placeholder={t("Ask a follow-up question or issue an instruction…", "继续提问或输入指令…")}
          onChange={event => setMessageInput(event.target.value)} />
      </label>
      <div className="row" style={{ gap: 8 }}>
        <select aria-label={t("Delivery timing", "发送时机")} value={when} disabled={sending} onChange={event => setWhen(event.target.value as "now" | "next")}>
          <option value="now">{t("Deliver now", "立即发送")}</option>
          <option value="next">{t("Queue after current turn", "本轮结束后发送")}</option>
        </select>
        <Button variant="primary" type="submit" disabled={sending || !messageInput.trim()}>
          <Send size={13} /> {sending ? t("Sending…", "正在发送…") : t("Send", "发送")}
        </Button>
      </div>
    </form>}
    {error != null && <Button onClick={resume}>{t("Resume events", "继续接收事件")}</Button>}
    {gap !== undefined && <p role="status">{t(`Retained events resume after sequence ${gap}.`, `已保留的事件从序号 ${gap} 之后继续。`)}</p>}
    {events.length === 0 && !error && <p className="empty">{t("Waiting for Session events.", "等待会话事件…")}</p>}
    <div className="rows">{events.map(event => <details className="row" key={event.seq}>
      <summary>{label(event.type)} · {date(event.time)}{event.turn_id && ` · ${event.turn_id}`}</summary>
      {event.payload != null && <pre className="record">{JSON.stringify(event.payload, null, 2)}</pre>}
    </details>)}</div>
    <Modal open={branchOpen} onOpenChange={next => { if (!busyAction) setBranchOpen(next) }} size="sm"
      title={t("Branch agent session", "创建会话分支")}
      description={t("Continue this conversation boundary on a forked target machine.", "在已派生的目标机器上从当前分叉点继续对话。")}
      footer={<>
        <Button variant="ghost" onClick={() => setBranchOpen(false)} disabled={Boolean(busyAction)}>{t("Cancel", "取消")}</Button>
        <Button variant="primary" type="submit" form="branch-agent-session-form" disabled={Boolean(busyAction) || !branchMachine || !branchOpId.trim()}>
          {busyAction === "branch" ? t("Branching…", "正在创建分支…") : t("Start branch", "启动分支")}
        </Button>
      </>}>
      <form id="branch-agent-session-form" className="stack" onSubmit={branchSession}>
        <label className="field">
          <span>{t("Target machine", "目标机器")}</span>
          {machines && machines.length > 0 ? <select value={branchMachine} required onChange={event => setBranchMachine(event.target.value)}>
            <option value="">{t("Select forked machine…", "选择派生机器…")}</option>
            {machines.filter(m => m.machine_id !== item.machine_id).map(m => (
              <option key={m.machine_id} value={m.machine_id}>{m.name} ({m.machine_id})</option>
            ))}
          </select> : <input value={branchMachine} required placeholder="m_..." onChange={event => setBranchMachine(event.target.value)} />}
        </label>
        <label className="field">
          <span>{t("Fork operation ID", "派生操作 ID")}</span>
          <input value={branchOpId} required placeholder="op_..." onChange={event => setBranchOpId(event.target.value)} />
        </label>
      </form>
    </Modal>
  </Section>
}
