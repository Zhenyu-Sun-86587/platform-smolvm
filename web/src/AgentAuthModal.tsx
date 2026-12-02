import { createContext, useCallback, useContext, useEffect, useRef, useState } from "react"
import type { ReactNode } from "react"
import { Check, Copy, ExternalLink } from "lucide-react"
import { api, fixtureScene, segment } from "./api"
import { Callout, useRemote } from "./common"
import { PreviewBrandLogo } from "./features/catalog/PreviewBrandLogo"
import { t } from "./i18n"
import { Button, Modal } from "./ui"
import styles from "./subscriptions.module.css"

export const providers = [
  { id: "claude-code", name: "Claude Code", logo: "claude", service: "Claude" },
  { id: "codex", name: "Codex", logo: "codex", service: "ChatGPT" },
  { id: "antigravity", name: "Antigravity", logo: "antigravity", service: "Google" },
] as const
export type Provider = typeof providers[number]
type Method = "device_code" | "oauth_pkce" | "import" | "setup_token"
type SyncResult = { machine_id: string; machine_name?: string; synced: boolean; error?: string; last_error?: string }
export type Account = {
  provider: Provider["id"]; connected: boolean; account_email?: string; plan_label?: string
  auto_sync: boolean; supported_methods?: Method[]; synced_machines?: SyncResult[]; sync_errors?: SyncResult[]
}
type Flow = { flow_id: string; authorize_url?: string; verification_uri?: string; user_code?: string; expires_in?: number; interval?: number }
type Pending = { status: "pending"; interval?: number }
const path = (provider: Provider) => "agent-accounts/" + provider.id
type AccountContext = {
  accounts?: Account[]; error?: unknown; canManage: boolean; revision: number; refresh: () => void
  open: (provider: Provider, action?: "sync" | "disconnect", auto?: boolean) => void
  names: ReadonlyMap<string, string>
}
const Subscriptions = createContext<AccountContext | null>(null)
export function useAccounts() { return useContext(Subscriptions)! }

export function SubscriptionAccounts({ children, revision, active, canManage, machines }: {
  children: ReactNode; revision: number; active: boolean; canManage: boolean; machines?: {machine_id: string; name: string}[]
}) {
  const [change, setChange] = useState(0)
  const refresh = useCallback(() => setChange(value => value + 1), [])
  const [dialog, setDialog] = useState<{ provider: Provider; action?: "sync" | "disconnect"; auto?: boolean }>()
  const list = useRemote<{items: Account[]}>(active || dialog ? "agent-accounts" : "", change + revision)
  const names = new Map(machines?.map(machine => [machine.machine_id, machine.name]))
  return <Subscriptions.Provider value={{ accounts: list.data?.items, error: list.error, canManage, revision: change + revision,
    refresh, names, open: (provider, action, auto) => setDialog({ provider, action, auto }) }}>
    {children}
    {dialog && <AgentAuthModal key={dialog.provider.id} provider={dialog.provider} initialAction={dialog.action} defaultAuto={dialog.auto}
      initial={list.data?.items.find(account => account.provider === dialog.provider.id)}
      close={() => setDialog(undefined)} />}
  </Subscriptions.Provider>
}

function deliveries(account?: Account) {
  return [...(account?.synced_machines ?? []), ...(account?.sync_errors ?? [])]
}

function providerURL(value?: string) {
  if (!value) return
  try {
    const url = new URL(value)
    if (url.protocol === "https:" && !url.username && !url.password) return url.href
  } catch { /* Incomplete authorization response. */ }
}

function SyncResults({ rows }: { rows?: SyncResult[] }) {
  const { names } = useAccounts()
  if (!rows?.length) return null
  return <ul className={styles.results} aria-label={t("Machine sync results")}>{rows.map(row =>
    <li key={row.machine_id}><strong>{names.get(row.machine_id) ?? row.machine_name ?? t("Private machine")}</strong>
      <span>{row.synced ? t("Synced") : (row.error || row.last_error) ? t("Sync failed") : t("Awaiting sync")}</span></li>)}</ul>
}

function AgentAuthModal({ provider, initial, initialAction, defaultAuto, close }: {
  provider: Provider; initial?: Account; initialAction?: "sync" | "disconnect"; defaultAuto?: boolean; close: () => void
}) {
  const { refresh } = useAccounts()
  const [saved, setSaved] = useState<Account>()
  const account = saved ?? initial
  const methods: Method[] = provider.id === "codex" ? ["device_code", "oauth_pkce", "import"] :
    provider.id === "claude-code" ? ["oauth_pkce", "setup_token", "import"] : ["oauth_pkce", "import"]
  const available = methods.filter(method => !account?.supported_methods?.length || account.supported_methods.includes(method))
  const [method, setMethod] = useState<Method>(available[0])
  const [auto, setAuto] = useState(account?.connected ? account.auto_sync : defaultAuto ?? true)
  const [flow, setFlow] = useState<Flow>()
  const [busy, setBusy] = useState(false)
  const [secret, setSecret] = useState("")
  const [error, setError] = useState<unknown>()
  const [notice, setNotice] = useState("")
  const [copied, setCopied] = useState(false)
  const [rows, setRows] = useState<SyncResult[]>()
  const [confirmDelete, setConfirmDelete] = useState(initialAction === "disconnect")
  const [disconnected, setDisconnected] = useState(false)
  const [done, setDone] = useState(false)
  const request = useRef(false)
  const autoRef = useRef(auto)
  autoRef.current = auto
  const endpoint = path(provider)
  const authorized = providerURL(flow?.authorize_url ?? flow?.verification_uri)
  const finish = useCallback((next: Account) => {
    setSaved(next); setRows(deliveries(next)); setAuto(next.auto_sync); setFlow(undefined); setSecret("")
    setDone(true); setNotice(t("Account connected")); refresh()
  }, [refresh])

  async function run(action: () => Promise<void>) {
    if (request.current) return
    request.current = true
    setBusy(true); setError(undefined); setNotice("")
    try { await action() } catch (problem) { setError(problem) }
    finally { request.current = false; setBusy(false) }
  }

  useEffect(() => {
    if (!flow || method !== "device_code") return
    const abort = new AbortController()
    const expires = Date.now() + (flow.expires_in ?? 600) * 1000
    let timer: ReturnType<typeof setTimeout>
    const schedule = (seconds: number) => { timer = setTimeout(poll, Math.max(1, seconds) * 1000) }
    async function poll() {
      try {
        if (Date.now() >= expires) throw new Error(t("Device code expired. Start again."))
        const value = await api.mutate<Account | Pending>(endpoint + "/complete", {
          method, flow_id: flow!.flow_id, auto_sync: autoRef.current,
        }, { signal: abort.signal })
        if (abort.signal.aborted) return
        if ("status" in value && value.status === "pending") schedule(value.interval ?? flow!.interval ?? 5)
        else if ("connected" in value && value.connected) finish(value)
        else throw new Error(t("Sign-in could not be confirmed."))
      } catch (problem) {
        if (!abort.signal.aborted) { setError(problem); setFlow(undefined) }
      }
    }
    schedule(flow.interval ?? 5)
    return () => { clearTimeout(timer); abort.abort() }
  }, [flow, method, endpoint, finish])

  const labels = {
    device_code: t("Device code"), oauth_pkce: t("Browser OAuth"), import: t("Import JSON"), setup_token: t("Setup token"),
  }
  const importPath = provider.id === "codex" ? "~/.codex/auth.json" : provider.id === "claude-code"
    ? "~/.claude/.credentials.json" : "~/.gemini/antigravity/oauth_creds.json"
  async function submit() {
    if ((method === "oauth_pkce" || method === "device_code") && !flow) {
      const next = await api.mutate<Flow>(endpoint + "/start", { method })
      if (!next.flow_id || !providerURL(next.authorize_url ?? next.verification_uri) ||
          method === "device_code" && !next.user_code) throw new Error(t("Incomplete sign-in response. Try again."))
      setFlow(next); setCopied(false); return
    }
    const raw = secret.trim()
    let body: object
    if (method === "import") {
      let credentials: unknown
      try { credentials = JSON.parse(raw) } catch { throw new Error(t("Enter a valid JSON object.")) }
      if (!credentials || typeof credentials !== "object" || Array.isArray(credentials)) throw new Error(t("Enter a valid JSON object."))
      body = { credentials_json: credentials }
    } else if (method === "setup_token") body = { setup_token: raw }
    else body = { flow_id: flow?.flow_id, ...(/^https?:\/\//i.test(raw) ? { callback_url: raw } : { code: raw }) }
    const next = await api.mutate<Account>(endpoint + "/complete", { method, ...body, auto_sync: auto })
    if (!next.connected) throw new Error(t("Sign-in could not be confirmed."))
    finish(next)
  }
  async function sync() {
    const value = await api.mutate<{results: SyncResult[]}>(endpoint + "/sync", {})
    setRows(value.results); setNotice(t(value.results.length ? "Sync finished" : "No running private machines")); refresh()
  }
  async function disconnect() {
    const receipt = await api.mutate<{sync_errors?: SyncResult[]}>(endpoint, {}, { method: "DELETE" })
    refresh()
    if (receipt.sync_errors?.length) {
      setDisconnected(true); setRows(receipt.sync_errors)
    } else close()
  }
  const syncing = useRef(false)
  useEffect(() => {
    if (initialAction === "sync" && initial?.connected && !syncing.current) {
      syncing.current = true
      void run(sync)
    }
  }, [initialAction, initial?.connected])

  const inputLabel = method === "import" ? t("Credential JSON") : method === "setup_token" ? t("Setup token") : t("Callback URL or code")
  const isAuth = method === "device_code" || method === "oauth_pkce"
  const showInput = !isAuth || method === "oauth_pkce" && flow
  return <Modal open onOpenChange={open => { if (!open) close() }} busy={busy}
    title={<span className={styles.modalTitle}><PreviewBrandLogo logo={provider.logo} size={26} />{provider.name}</span>}
    description={t("Subscription account") + " · " + provider.service} className={styles.authModal}>
    <div className={styles.form}>
      {disconnected ? <><p>{t("Account disconnected. Cleanup is pending on these machines.")}</p>
        <SyncResults rows={rows} /><Button onClick={close}>{t("Close")}</Button></> : account?.connected ? <>
        <strong className={styles.connected} data-connected="true">{t("Connected")}{account.account_email && " · " + account.account_email}</strong>
        {account.plan_label && <p>{account.plan_label}</p>}
        {!confirmDelete && <label className={styles.check}><input type="checkbox" checked={auto} disabled={busy} onChange={event => {
          const next = event.target.checked
          void run(async () => {
            const updated = await api.mutate<Account>(endpoint, { auto_sync: next }, { method: "PATCH" })
            setSaved(updated); setAuto(updated.auto_sync); refresh()
          })
        }} />{t("Auto-sync to all private machines")}</label>}
        <SyncResults rows={rows ?? deliveries(account)} />
        {done && auto && !(rows ?? deliveries(account))?.length && <p>{t("No running private machines")}</p>}
        {confirmDelete ? <><p>{t("Disconnect this subscription and remove its credentials from running private machines?")}</p>
          <div className={styles.actions}><Button disabled={busy} onClick={() => setConfirmDelete(false)}>{t("Cancel")}</Button>
            <Button variant="danger" disabled={busy} onClick={() => void run(disconnect)}>{t("Disconnect")}</Button></div></> :
          <div className={styles.actions}><Button disabled={busy} onClick={() => setConfirmDelete(true)}>{t("Disconnect")}</Button>
            <Button disabled={busy} onClick={() => void run(sync)}>{t("Sync to machines")}</Button>
            {done && <Button variant="primary" onClick={close}>{t("Done")}</Button>}</div>}
      </> : <>
        <div className={styles.methods} role="group" aria-label={t("Sign-in method")}>{available.map(item =>
          <button key={item} disabled={busy} type="button" aria-pressed={method === item} onClick={() => {
            if (item === method) return
            setMethod(item); setFlow(undefined); setSecret(""); setError(undefined); setNotice(""); setCopied(false)
          }}>{labels[item]}</button>)}</div>
        <form className={styles.form} onSubmit={event => { event.preventDefault(); void run(submit) }}>
          <p>{method === "import" ? <>{t("Paste the contents of")} <code>{importPath}</code></> :
            method === "setup_token" ? <>{t("Generate a token with")} <code>claude setup-token</code></> :
            method === "device_code" ? t("Open the verification page and enter your device code. Keep this dialog open.") :
            t("Authorize in your browser, then paste the callback URL or code here.")}</p>
          {flow?.user_code && <button className={styles.deviceCode} type="button" onClick={async () => {
            try { await navigator.clipboard.writeText(flow.user_code!); setCopied(true) }
            catch { setError(new Error(t("Copy unavailable"))) }
          }} aria-label={t("Copy device code")}><code>{flow.user_code}</code>{copied ? <Check size={16}/> : <Copy size={16}/>}</button>}
          {authorized && <a className={styles.authorize} href={authorized} target="_blank" rel="noopener noreferrer">
            {t("Open authorization page")} <ExternalLink size={14}/></a>}
          {showInput && <label className="field"><span>{inputLabel}</span>
            {method === "import" ? <textarea required value={secret} onChange={event => setSecret(event.target.value)} rows={5}
              spellCheck={false} autoComplete="off" autoCapitalize="none" /> : <input required type="password" autoComplete="off"
              value={secret} onChange={event => setSecret(event.target.value)} />}</label>}
          <label className={styles.check}><input type="checkbox" checked={auto} onChange={event => setAuto(event.target.checked)}/>
            {t("Auto-sync to all private machines")}</label>
          {method === "device_code" && flow ? <p role="status">{t("Waiting for authorization…")}</p> :
            <Button variant="primary" type="submit" disabled={Boolean(fixtureScene) || busy || Boolean(showInput && !secret.trim())}>
              {busy ? t("Working…") : showInput ? t("Connect account") : method === "device_code" ? t("Get device code") : t("Start authorization")}</Button>}
        </form>
        {fixtureScene && <p>{t("Connections are unavailable in preview.")}</p>}
      </>}
      {notice && <p role="status">{notice}</p>}<Callout error={error} />
    </div>
  </Modal>
}

type MachineAccount = { provider: string; account_connected: boolean; account_email?: string; synced: boolean; last_error?: string }
export function MachineAccounts({ machine, running }: { machine: string; running: boolean }) {
  const { revision, refresh, open, canManage } = useAccounts()
  const endpoint = "machines/" + segment(machine) + "/agent-auth"
  const status = useRemote<{items: MachineAccount[]}>(endpoint, revision)
  const [busy, setBusy] = useState("")
  const [error, setError] = useState<unknown>()
  const sync = async (provider: Provider) => {
    setBusy(provider.id); setError(undefined)
    try { await api.mutate(endpoint + "/sync", { provider: provider.id }); refresh() }
    catch (problem) { setError(problem) } finally { setBusy("") }
  }
  return <section className={styles.machinePanel} aria-label={t("Coding agent subscriptions")}>
    <div><span className={styles.eyebrow}>{t("Coding agents")}</span><h2>{t("Machine sign-in")}</h2>
      <p>{t("Connect a subscription or sync an existing account to this machine.")}</p></div>
    <div className={styles.machineList}>{providers.map(provider => {
      const item = status.data?.items.find(row => row.provider === provider.id)
      return <div key={provider.id} data-machine-agent={provider.id}><PreviewBrandLogo logo={provider.logo} size={22}/>
        <span><strong>{provider.name}</strong><small>{item ? item.synced ? t("Synced") : item.last_error ? t("Sync failed") :
          item.account_connected ? t("Awaiting sync") : t("Not connected") : t(status.error ? "Accounts unavailable" : "Loading")}{item?.account_email && " · " + item.account_email}</small></span>
        <Button size="sm" disabled={!item || !canManage || Boolean(busy) || item.account_connected && !running}
          onClick={() => item?.account_connected ? void sync(provider) : open(provider)}>
          {busy === provider.id ? t("Syncing…") : item?.account_connected ? t("Sync to this machine") : t("Connect")}</Button></div>
    })}{!running && <p>{t("Start the machine to sync accounts.")}</p>}<Callout error={error ?? status.error}/></div>
  </section>
}
