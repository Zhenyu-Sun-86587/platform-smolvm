import { t } from "./i18n"
import { ExternalLink, Link2, Plus, RefreshCw } from "lucide-react"
import { useEffect, useState } from "react"
import { ComposioResource } from "../../sdk/typescript/src/composio"
import type { ComposioConnection, ComposioBinding, ComposioProject } from "../../sdk/typescript/src/composio"
import type { Machine } from "../../sdk/typescript/src/index"
import { api, fixtureScene } from "./api"
import { DocumentationLink } from "./features/catalog/DocumentationLink"
import { useAdvancedMode } from "./advanced-mode"
import { IntegrationCatalog } from "./IntegrationCatalog"
import styles from "./subscriptions.module.css"
import { Callout, Section, State, str, useRemote } from "./common"
import type { Actions } from "./main"
import { Button, EmptyState, PageHeader, Skeleton } from "./ui"

const composio = new ComposioResource(api)
const statuses: Record<ComposioConnection["status"], [string, string]> = {
  active: ["Authorized", "已授权"],
  pending: ["Awaiting authorization", "等待授权"],
  expired: ["Expired", "已过期"],
  canceled: ["Canceled", "已取消"],
  failed: ["Authorization failed", "授权失败"],
  unknown: ["Awaiting confirmation", "等待确认"],
}

const connectionStatus = (connection: ComposioConnection) =>
  connection.cancellation_pending ? t("Canceled on platform · provider cleanup pending", "平台已取消，等待服务商清理") : t(...statuses[connection.status])

function authorizationURL(target?: string) {
  if (!target) return
  try {
    const url = new URL(target)
    if (url.protocol === "https:" && !url.username && !url.password) return url.href
  } catch {}
}

export function ComposioPage({ actions, revision, machines, admin }: { admin: boolean; actions: Actions; revision: number; machines?: Machine[] }) {
  const advanced = useAdvancedMode()
  const [query, setQuery] = useState("")
  const project = useRemote<ComposioProject & {configured?: boolean; base_url?: string}>(admin ? "integrations/composio/project" : "", revision)
  const configured = project.data?.configured ?? project.data?.api_key_configured
  const configure = () => actions.dialog({
    title: t("Configure Composio"), submit: t("Save"),
    description: fixtureScene ? t("Preview only. Use sample values.") : undefined,
    fields: [
      { name: "key", label: t("Composio API key"), type: "password", required: !configured },
      { name: "webhook", label: t("Webhook secret (optional)"), type: "password" },
      ...(advanced ? [{ name: "endpoint", label: t("Composio API base URL"), value: project.data?.base_url,
        note: t("To change the API endpoint, also enter the key for the new endpoint.") }] : []),
    ],
    act: async form => {
      const key = str(form, "key").trim()
      const webhook = str(form, "webhook").trim()
      const endpoint = str(form, "endpoint").trim()
      const changed = advanced && endpoint !== (project.data?.base_url ?? "")
      if (changed && !key) throw new Error(t("Enter the API key for the new endpoint."))
      if (!key && !webhook) throw new Error(t("Enter a project API key or webhook secret."))
      const config = { api_key: key || undefined, webhook_secret: webhook || undefined, base_url: changed ? endpoint : undefined }
      await actions.tracked(intent => composio.configureProject(config, { intent }))
      actions.refresh()
    },
  })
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
    let timer: ReturnType<typeof setTimeout> | undefined
    let inFlight = false
    const schedule = () => {
      clearTimeout(timer)
      if (!abort.signal.aborted && document.visibilityState === "visible") {
        timer = setTimeout(() => void refresh(), 3000)
      }
    }
    const refresh = async () => {
      if (abort.signal.aborted || inFlight || document.visibilityState !== "visible") return
      clearTimeout(timer)
      inFlight = true
      try {
        const results = await Promise.allSettled(ids.map(id => composio.connection(id, abort.signal)))
        if (abort.signal.aborted) return
        const current = new Map<string, ComposioConnection>()
        for (const result of results) {
          if (result.status === "fulfilled") current.set(result.value.id, result.value)
        }
        setConnections(values => values?.map(item =>
          item.status === "pending" ? current.get(item.id) ?? item : item))
        setNotice(value => value?.status === "pending" ? current.get(value.id) ?? value : value)
      } finally {
        inFlight = false
        schedule()
      }
    }
    const onVisible = () => {
      if (document.visibilityState === "visible") {
        void refresh()
      } else {
        clearTimeout(timer)
      }
    }
    document.addEventListener("visibilitychange", onVisible)
    schedule()
    return () => {
      abort.abort()
      clearTimeout(timer)
      document.removeEventListener("visibilitychange", onVisible)
    }
  }, [pendingIDs])

  const start = (expired?: ComposioConnection, toolkit?: string) => actions.dialog({
    title: expired ? t(`Authorize ${expired.toolkit} again`, `重新授权 ${expired.toolkit}`) : t("Connect an app", "连接应用"),
    description: expired ? t("Give the new connection an alias, then select it for any machines that should use it.", "为新连接设置别名，再将它绑定到需要使用的机器。") : undefined,
    submit: t("Start authorization", "开始授权"),
    fields: [
      { name: "toolkit", label: t("Toolkit", "工具包"), value: expired?.toolkit ?? toolkit, required: true },
      { name: "alias", label: t("Account alias", "账户别名"), required: true },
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
    title: t(`Cancel authorization for ${connection.alias}?`, `取消「${connection.alias}」的授权？`),
    submit: t("Cancel authorization", "取消授权"),
    act: async () => {
      const value = await actions.tracked(intent => composio.cancelConnection(connection.id, { intent }))
      setNotice(value)
      actions.refresh()
    },
  })

  return <>
    <PageHeader title={t("Integrations")} icon={<Link2 />}
      actions={<DocumentationLink/>}/>
    <IntegrationCatalog project={admin ? {configured, configure} : undefined} query={query} setQuery={setQuery} connect={toolkit => {
      if (fixtureScene) actions.dialog({ title: toolkit, description: t("Connections are unavailable in preview."),
        submit: t("Close"), act: async () => {} })
      else if (admin && configured === false) configure()
      else start(undefined, toolkit)
    }}/>
    {(!admin || configured) && <div className={styles.project}>
      <div><h2>{t("App connections", "应用连接")}</h2><p>{t("Manage personal app connections and machine bindings.")}</p></div>
      <Button onClick={() => start(undefined, query.trim() || undefined)}><Plus size={14}/>{t("Connect an app")}</Button>
    </div>}
    <Callout error={project.error}/>
    <Callout error={error} />
    {notice && <div className="row" role="status"><strong>{notice.alias}</strong><span>{connectionStatus(notice)}</span>
      <AuthorizationLink connection={notice} />
    </div>}
    {(configured !== false || Boolean(connections?.length)) && <><Section title={t("Your connections", "我的连接")}>
      {!connections && !error && <Skeleton className="h-24" />}
      {connections?.length === 0 && <EmptyState icon={<Link2 size={17} />}
        title={t("No app connections yet", "暂无应用连接")}
        description={t("Connect an app to make it available to your machines.", "连接应用后，即可将它绑定到机器。")} />}
      <div className="rows">{connections?.filter(item => (item.alias + " " + item.toolkit).toLowerCase().includes(query.toLowerCase().trim())).map(connection => <div className="row" key={connection.id}>
        <strong>{connection.alias}</strong><span>{connection.toolkit}</span><State value={connectionStatus(connection)} />
        <AuthorizationLink connection={connection} />
        <Button variant="secondary" onClick={() => refresh(connection)} disabled={refreshing !== undefined} aria-label={t(`Refresh ${connection.alias}`, `刷新 ${connection.alias}`)}>
          <RefreshCw size={14} /> {t("Refresh", "刷新")}
        </Button>
        {connection.status === "pending" && <Button variant="secondary" onClick={() => cancel(connection)}>{t("Cancel", "取消")}</Button>}
        {(connection.status === "expired" || connection.status === "failed" || connection.status === "canceled") &&
          <Button variant="secondary" onClick={() => start(connection)}>{t("Authorize again", "重新授权")}</Button>}
      </div>)}</div>
    </Section>
    <Section title={t("Machine bindings", "机器绑定")}>
      <label className="field"><span>{t("Machine", "机器")}</span><select value={machine} onChange={event => setMachine(event.target.value)}>
        <option value="">{t("Select a machine", "选择机器")}</option>
        {machines?.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
      </select></label>
      {machine && <MachineBindings key={machine} machine={machine} connections={connections ?? []} actions={actions} revision={revision} />}
    </Section>
    </>}
  </>
}

function AuthorizationLink({ connection }: { connection: ComposioConnection }) {
  const href = connection.status === "pending" ? authorizationURL(connection.redirect_url) : undefined
  return href && <a href={href} target="_blank" rel="noopener noreferrer">{t("Authorize", "授权")} <ExternalLink size={14} /></a>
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
      title: toolkit ? t(`Select a ${toolkit} connection`, `选择 ${toolkit} 连接`) : t("Bind an app connection", "绑定应用连接"),
      submit: t("Save binding", "保存绑定"),
      fields: [{ name: "connection", label: t("Connection", "连接"), required: true,
        options: choices.map(item => ({ value: item.id, label: `${item.alias} · ${item.toolkit}` })) }],
      act: async form => {
        const chosen = choices.find(item => item.id === str(form, "connection"))
        if (!chosen) throw new Error(t("Select a connection", "请选择连接"))
        await actions.tracked(intent => composio.bind(machine, chosen.toolkit, chosen.id, { intent }))
        actions.refresh()
      },
    })
  }

  return <>
    <Callout error={error} />
    {!bindings && !error && <Skeleton className="h-24" />}
    {bindings?.length === 0 && <EmptyState icon={<Link2 size={18} />} title={t("No connected apps", "尚未绑定应用")}
      description={t("Choose an authorized app to make it available on this machine.", "选择已授权的应用，即可在这台机器上使用。")} />}
    <div className="rows">{bindings?.map(item => {
      const connection = connections.find(value => value.id === item.connection_id)
      const status = connection?.status ?? item.status
      return <div className="row" key={item.toolkit}>
        <strong>{item.toolkit}</strong><span>{connection?.alias ?? item.alias ?? t("Connected account", "已连接账户")}</span>
        <State value={status ? t(...statuses[status]) : t("Bound", "已绑定")} />
        <Button variant="secondary" disabled={!active.some(value => value.toolkit === item.toolkit)}
          onClick={() => bind(item.toolkit)}>{t("Change account", "切换账户")}</Button>
      </div>
    })}</div>
    <Button variant="secondary" disabled={!bindings || active.length === 0} onClick={() => bind()}>{t("Bind an app", "绑定应用")}</Button>
  </>
}
