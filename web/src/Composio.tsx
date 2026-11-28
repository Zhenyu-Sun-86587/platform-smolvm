import { ExternalLink, Link2, Plus, RefreshCw } from "lucide-react"
import { useEffect, useState } from "react"
import { ComposioResource } from "../../sdk/typescript/src/composio"
import type { ComposioConnection, ComposioBinding } from "../../sdk/typescript/src/composio"
import type { Machine } from "../../sdk/typescript/src/index"
import { api } from "./api"
import { Callout, Section, State, str } from "./common"
import type { Actions } from "./main"
import { Button, PageHeader, Skeleton } from "./ui"

const composio = new ComposioResource(api)
const statuses: Record<ComposioConnection["status"], string> = {
  active: "Authorized",
  pending: "Awaiting authorization",
  expired: "Expired",
  canceled: "Canceled",
  failed: "Authorization failed",
  unknown: "Outcome unknown",
}

const connectionStatus = (connection: ComposioConnection) =>
  connection.cancellation_pending ? "Canceled on platform · provider cleanup pending" : statuses[connection.status]

function authorizationURL(target?: string) {
  if (!target) return
  try {
    const url = new URL(target)
    if (url.protocol === "https:" && !url.username && !url.password) return url.href
  } catch {}
}

export function ComposioPage({ actions, revision, machines }: { actions: Actions; revision: number; machines?: Machine[] }) {
  const [connections, setConnections] = useState<ComposioConnection[]>()
  const [error, setError] = useState<unknown>()
  const [notice, setNotice] = useState<ComposioConnection>()
  const [refreshing, setRefreshing] = useState<string>()
  const [machine, setMachine] = useState("")
  const pendingIDs = (connections ?? []).filter(item => item.status === "pending").map(item => item.id).join(",")
  useEffect(() => {
    const abort = new AbortController()
    composio.connections(abort.signal).then(values => {
      if (!abort.signal.aborted) {
        setConnections(values)
        setError(undefined)
      }
    }).catch(failure => { if (!abort.signal.aborted) setError(failure) })
    return () => abort.abort()
  }, [revision])
  useEffect(() => {
    if (!pendingIDs) return
    const abort = new AbortController()
    const ids = pendingIDs.split(",")
    let timer: ReturnType<typeof setTimeout>
    const refresh = async () => {
      const results = await Promise.allSettled(ids.map(id => composio.connection(id, abort.signal)))
      if (abort.signal.aborted) return
      const current = new Map<string, ComposioConnection>()
      for (const result of results) {
        if (result.status === "fulfilled") current.set(result.value.id, result.value)
      }
      setConnections(values => values?.map(item =>
        item.status === "pending" ? current.get(item.id) ?? item : item))
      setNotice(value => value?.status === "pending" ? current.get(value.id) ?? value : value)
      timer = setTimeout(refresh, 3000)
    }
    timer = setTimeout(refresh, 3000)
    return () => { abort.abort(); clearTimeout(timer) }
  }, [pendingIDs])

  const start = (expired?: ComposioConnection) => actions.dialog({
    title: expired ? `Authorize ${expired.toolkit} again` : "Connect an app",
    description: expired ? "Give the new connection an alias, then select it for any machines that should use it." : undefined,
    submit: "Start authorization",
    fields: [
      { name: "toolkit", label: "Toolkit", value: expired?.toolkit, required: true },
      { name: "alias", label: "Account alias", required: true },
    ],
    act: async form => {
      const value = await actions.tracked(intent =>
        composio.connect(str(form, "toolkit").trim().toLowerCase(), str(form, "alias").trim(), { intent }))
      setNotice(value)
      actions.refresh()
    },
  })

  const refresh = async (connection: ComposioConnection) => {
    setRefreshing(connection.id)
    setError(undefined)
    try {
      const value = await composio.connection(connection.id)
      setConnections(values => values?.map(item => item.id === value.id ? value : item))
      setNotice(previous => previous?.id === value.id ? value : previous)
      actions.refresh()
    } catch (failure) {
      setError(failure)
    } finally {
      setRefreshing(undefined)
    }
  }

  const cancel = (connection: ComposioConnection) => actions.dialog({
    title: `Cancel authorization for ${connection.alias}?`,
    submit: "Cancel authorization",
    act: async () => {
      const value = await actions.tracked(intent => composio.cancelConnection(connection.id, { intent }))
      setNotice(value)
      actions.refresh()
    },
  })

  return <>
    <PageHeader title="App connections" icon={<Link2 />}
      actions={<Button onClick={() => start()}><Plus size={14} /> Connect an app</Button>} />
    <Callout error={error} />
    {notice && <div className="row" role="status"><strong>{notice.alias}</strong><span>{connectionStatus(notice)}</span>
      <AuthorizationLink connection={notice} />
    </div>}
    <Section title="Your connections">
      {!connections && !error && <Skeleton className="h-24" />}
      {connections?.length === 0 && <p>No app connections yet.</p>}
      <div className="rows">{connections?.map(connection => <div className="row" key={connection.id}>
        <strong>{connection.alias}</strong><span>{connection.toolkit}</span><State value={connectionStatus(connection)} />
        <AuthorizationLink connection={connection} />
        <Button variant="secondary" onClick={() => refresh(connection)} disabled={refreshing !== undefined} aria-label={`Refresh ${connection.alias}`}>
          <RefreshCw size={14} /> Refresh
        </Button>
        {connection.status === "pending" && <Button variant="secondary" onClick={() => cancel(connection)}>Cancel</Button>}
        {(connection.status === "expired" || connection.status === "failed" || connection.status === "canceled") &&
          <Button variant="secondary" onClick={() => start(connection)}>Authorize again</Button>}
      </div>)}</div>
    </Section>
    <Section title="Machine bindings">
      <label className="field"><span>Machine</span><select value={machine} onChange={event => setMachine(event.target.value)}>
        <option value="">Select a machine</option>
        {machines?.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
      </select></label>
      {machine && <MachineBindings key={machine} machine={machine} connections={connections ?? []} actions={actions} revision={revision} />}
    </Section>
  </>
}

function AuthorizationLink({ connection }: { connection: ComposioConnection }) {
  const href = connection.status === "pending" ? authorizationURL(connection.redirect_url) : undefined
  return href && <a href={href} target="_blank" rel="noopener noreferrer">Authorize <ExternalLink size={14} /></a>
}

function MachineBindings({ machine, connections, actions, revision }: {
  machine: string; connections: ComposioConnection[]; actions: Actions; revision: number
}) {
  const [bindings, setBindings] = useState<ComposioBinding[]>()
  const [error, setError] = useState<unknown>()
  useEffect(() => {
    const abort = new AbortController()
    composio.bindings(machine, abort.signal).then(values => {
      if (!abort.signal.aborted) {
        setBindings(values)
        setError(undefined)
      }
    }).catch(failure => { if (!abort.signal.aborted) setError(failure) })
    return () => abort.abort()
  }, [machine, revision])

  const active = connections.filter(item => item.status === "active")
  const bind = (toolkit?: string) => {
    const choices = active.filter(item => !toolkit || item.toolkit === toolkit)
    actions.dialog({
      title: toolkit ? `Select a ${toolkit} connection` : "Bind an app connection",
      submit: "Save binding",
      fields: [{ name: "connection", label: "Connection", required: true,
        options: choices.map(item => ({ value: item.id, label: `${item.alias} · ${item.toolkit}` })) }],
      act: async form => {
        const chosen = choices.find(item => item.id === str(form, "connection"))
        if (!chosen) throw new Error("Select a connection")
        await actions.tracked(intent => composio.bind(machine, chosen.toolkit, chosen.id, { intent }))
        actions.refresh()
      },
    })
  }

  return <>
    <Callout error={error} />
    {!bindings && !error && <Skeleton className="h-24" />}
    {bindings?.length === 0 && <p>No app connections are bound to this machine.</p>}
    <div className="rows">{bindings?.map(item => {
      const connection = connections.find(value => value.id === item.connection_id)
      const status = connection?.status ?? item.status
      return <div className="row" key={item.toolkit}>
        <strong>{item.toolkit}</strong><span>{connection?.alias ?? item.alias ?? item.connection_id}</span>
        <State value={status ? statuses[status] : "Bound"} />
        <Button variant="secondary" disabled={!active.some(value => value.toolkit === item.toolkit)}
          onClick={() => bind(item.toolkit)}>Change account</Button>
      </div>
    })}</div>
    <Button variant="secondary" disabled={!bindings || active.length === 0} onClick={() => bind()}>Bind an app</Button>
  </>
}
