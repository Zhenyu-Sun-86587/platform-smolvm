import { createContext, useCallback, useContext, useEffect, useRef, useState } from "react"
import type { ReactNode } from "react"
import { Check, Copy, ExternalLink, Plus } from "lucide-react"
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
type SyncResult = {
  machine_id: string; machine_name?: string; account_id?: string; account_label?: string; account_email?: string
  synced: boolean; error?: string; last_error?: string
}
export type AccountEntry = {
  account_id: string; provider: Provider["id"]; label?: string; account_email?: string; plan_label?: string
  auth_method?: string; is_default: boolean; synced_machine_count?: number; assigned_machine_ids?: string[]
  synced_machines?: SyncResult[]; sync_errors?: SyncResult[]
}
export type AccountOption = {
  account_id: string; label?: string; account_email?: string; plan_label?: string; auth_method?: string; is_default: boolean
}
export type Account = {
  provider: Provider["id"]; connected: boolean; default_account_id?: string; account_count?: number
  account_email?: string; plan_label?: string; auto_sync: boolean; supported_methods?: Method[]
  synced_machines?: SyncResult[]; sync_errors?: SyncResult[]; accounts?: AccountEntry[]
}
export type MachineRef = { machine_id: string; name: string; visibility?: string; power_state?: string }
type Flow = { flow_id: string; authorize_url?: string; verification_uri?: string; user_code?: string; expires_in?: number; interval?: number }
type Pending = { status: "pending"; interval?: number }
type ModalAction = "manage" | "add" | "sync" | "disconnect"
const path = (provider: Provider) => "agent-accounts/" + provider.id

export function accountDisplayName(item?: { label?: string; account_email?: string; account_id?: string }) {
  return item?.label?.trim() || item?.account_email?.trim() || item?.account_id || t("Account")
}

type AccountContext = {
  accounts?: Account[]; error?: unknown; canManage: boolean; revision: number; refresh: () => void
  open: (provider: Provider, action?: ModalAction, auto?: boolean, accountId?: string) => void
  names: ReadonlyMap<string, string>
  privateMachines: MachineRef[]
}
const Subscriptions = createContext<AccountContext | null>(null)
export function useAccounts() { return useContext(Subscriptions)! }

export function SubscriptionAccounts({ children, revision, active, canManage, machines }: {
  children: ReactNode; revision: number; active: boolean; canManage: boolean; machines?: MachineRef[]
}) {
  const [change, setChange] = useState(0)
  const refresh = useCallback(() => setChange(value => value + 1), [])
  const [dialog, setDialog] = useState<{ provider: Provider; action?: ModalAction; auto?: boolean; accountId?: string }>()
  const list = useRemote<{items: Account[]}>(active || dialog ? "agent-accounts" : "", change + revision)
  const names = new Map(machines?.map(machine => [machine.machine_id, machine.name]))
  const privateMachines = (machines ?? []).filter(m => !m.visibility || m.visibility === "private")
  return <Subscriptions.Provider value={{
    accounts: list.data?.items, error: list.error, canManage, revision: change + revision,
    refresh, names, privateMachines,
    open: (provider, action, auto, accountId) => setDialog({ provider, action, auto, accountId }),
  }}>
    {children}
    {dialog && <AgentAuthModal
      key={dialog.provider.id + ":" + (dialog.action ?? "") + ":" + (dialog.accountId ?? "")}
      provider={dialog.provider} initialAction={dialog.action} initialAccountId={dialog.accountId} defaultAuto={dialog.auto}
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
    <li key={row.machine_id}>
      <strong>{names.get(row.machine_id) ?? row.machine_name ?? t("Private machine")}</strong>
      <span>{row.synced ? t("Synced") : (row.error || row.last_error) ? t("Sync failed") : t("Awaiting sync")}
        {(row.account_label || row.account_email) && " · " + (row.account_label || row.account_email)}</span>
    </li>)}</ul>
}

function AgentAuthModal({ provider, initial, initialAction, initialAccountId, defaultAuto, close }: {
  provider: Provider; initial?: Account; initialAction?: ModalAction; initialAccountId?: string; defaultAuto?: boolean; close: () => void
}) {
  const { refresh, privateMachines } = useAccounts()
  const [saved, setSaved] = useState<Account>()
  const account = saved ?? initial
  const items = account?.accounts ?? []
  const hasAccounts = items.length > 0 || Boolean(account?.connected)
  const initialView: "manage" | "add" | "push" =
    initialAction === "add" || !hasAccounts ? "add" :
    initialAction === "sync" ? "push" : "manage"

  const [view, setView] = useState<"manage" | "add" | "push">(initialView)
  const [replaceId, setReplaceId] = useState<string>("")
  const [labelInput, setLabelInput] = useState("")
  const [setAsDefault, setSetAsDefault] = useState(false)
  const [editingId, setEditingId] = useState<string>("")
  const [editingLabel, setEditingLabel] = useState("")
  const [confirmDeleteId, setConfirmDeleteId] = useState<string>("")
  const [confirmDeleteAll, setConfirmDeleteAll] = useState(initialAction === "disconnect")
  const [disconnected, setDisconnected] = useState(false)

  // Push / assign to machines view state
  const defaultTargetAccount = initialAccountId || account?.default_account_id || items[0]?.account_id || ""
  const [pushAccountId, setPushAccountId] = useState(defaultTargetAccount)
  const [selectedMachines, setSelectedMachines] = useState<string[]>(() => {
    const entry = items.find(i => i.account_id === defaultTargetAccount)
    if (entry?.assigned_machine_ids?.length) return entry.assigned_machine_ids
    return privateMachines.map(m => m.machine_id)
  })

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
  const request = useRef(false)
  const autoRef = useRef(auto)
  autoRef.current = auto
  const labelRef = useRef(labelInput)
  labelRef.current = labelInput
  const replaceRef = useRef(replaceId)
  replaceRef.current = replaceId
  const defaultRef = useRef(setAsDefault)
  defaultRef.current = setAsDefault

  const endpoint = path(provider)
  const authorized = providerURL(flow?.authorize_url ?? flow?.verification_uri)

  useEffect(() => {
    if (!pushAccountId && (account?.default_account_id || items[0]?.account_id)) {
      setPushAccountId(account?.default_account_id || items[0]?.account_id || "")
    }
  }, [account?.default_account_id, items, pushAccountId])

  const finishConnect = useCallback((next: Account) => {
    setSaved(next); setRows(deliveries(next)); setAuto(next.auto_sync)
    setFlow(undefined); setSecret(""); setLabelInput(""); setReplaceId(""); setSetAsDefault(false)
    setView("manage"); setNotice(t(replaceRef.current ? "Account credentials replaced" : "Account connected")); refresh()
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
        const payload: Record<string, unknown> = {
          method, flow_id: flow!.flow_id, auto_sync: autoRef.current,
        }
        if (labelRef.current.trim()) payload.label = labelRef.current.trim()
        if (replaceRef.current) payload.account_id = replaceRef.current
        if (defaultRef.current) payload.set_default = true
        const value = await api.mutate<Account | Pending>(endpoint + "/complete", payload, { signal: abort.signal })
        if (abort.signal.aborted) return
        if ("status" in value && value.status === "pending") schedule(value.interval ?? flow!.interval ?? 5)
        else if ("connected" in value && value.connected) finishConnect(value)
        else throw new Error(t("Sign-in could not be confirmed."))
      } catch (problem) {
        if (!abort.signal.aborted) { setError(problem); setFlow(undefined) }
      }
    }
    schedule(flow.interval ?? 5)
    return () => { clearTimeout(timer); abort.abort() }
  }, [flow, method, endpoint, finishConnect])

  const labels = {
    device_code: t("Device code"), oauth_pkce: t("Browser OAuth"), import: t("Import JSON"), setup_token: t("Setup token"),
  }
  const importPath = provider.id === "codex" ? "~/.codex/auth.json" : provider.id === "claude-code"
    ? "~/.claude/.credentials.json" : "~/.gemini/antigravity/oauth_creds.json"

  async function submitAdd() {
    if ((method === "oauth_pkce" || method === "device_code") && !flow) {
      const startBody: Record<string, unknown> = { method }
      if (labelInput.trim()) startBody.label = labelInput.trim()
      if (replaceId) startBody.account_id = replaceId
      const next = await api.mutate<Flow>(endpoint + "/start", startBody)
      if (!next.flow_id || !providerURL(next.authorize_url ?? next.verification_uri) ||
          method === "device_code" && !next.user_code) throw new Error(t("Incomplete sign-in response. Try again."))
      setFlow(next); setCopied(false); return
    }
    const raw = secret.trim()
    let body: Record<string, unknown>
    if (method === "import") {
      let credentials: unknown
      try { credentials = JSON.parse(raw) } catch { throw new Error(t("Enter a valid JSON object.")) }
      if (!credentials || typeof credentials !== "object" || Array.isArray(credentials)) throw new Error(t("Enter a valid JSON object."))
      body = { credentials_json: credentials }
    } else if (method === "setup_token") body = { setup_token: raw }
    else body = { flow_id: flow?.flow_id, ...(/^https?:\/\//i.test(raw) ? { callback_url: raw } : { code: raw }) }
    if (labelInput.trim()) body.label = labelInput.trim()
    if (replaceId) body.account_id = replaceId
    if (!hasAccounts) body.auto_sync = auto
    if (hasAccounts && setAsDefault) body.set_default = true
    const next = await api.mutate<Account>(endpoint + "/complete", { method, ...body })
    if (!next.connected) throw new Error(t("Sign-in could not be confirmed."))
    finishConnect(next)
  }

  async function pushToSelected() {
    if (!pushAccountId) return
    const value = await api.mutate<{results: SyncResult[]}>(
      endpoint + "/" + segment(pushAccountId) + "/sync",
      { machine_ids: selectedMachines, assign: true },
    )
    setRows(value.results)
    setNotice(t(value.results.length ? "Delivered account to selected machines" : "No private machines selected"))
    refresh()
  }

  async function setDefaultAccount(accountId: string) {
    const updated = await api.mutate<Account>(endpoint + "/" + segment(accountId), { is_default: true }, { method: "PATCH" })
    setSaved(updated); setNotice(t("Default account updated")); refresh()
  }

  async function saveLabel(accountId: string) {
    const updated = await api.mutate<Account>(endpoint + "/" + segment(accountId), { label: editingLabel.trim() }, { method: "PATCH" })
    setSaved(updated); setEditingId(""); setNotice(t("Account label updated")); refresh()
  }

  async function disconnectOne(accountId: string) {
    const receipt = await api.mutate<{summary?: Account; sync_errors?: SyncResult[]}>(endpoint + "/" + segment(accountId), {}, { method: "DELETE" })
    setConfirmDeleteId(""); refresh()
    if (receipt.summary) {
      setSaved(receipt.summary)
      if (!receipt.summary.connected) {
        if (receipt.sync_errors?.length) { setDisconnected(true); setRows(receipt.sync_errors) }
        else close()
        return
      }
      setNotice(t("Account disconnected"))
      if (receipt.sync_errors?.length) setRows(receipt.sync_errors)
    } else close()
  }

  async function disconnectAll() {
    const receipt = await api.mutate<{sync_errors?: SyncResult[]}>(endpoint, {}, { method: "DELETE" })
    refresh()
    if (receipt.sync_errors?.length) {
      setDisconnected(true); setRows(receipt.sync_errors)
    } else close()
  }

  function openPushFor(accountId: string) {
    const entry = items.find(i => i.account_id === accountId)
    setPushAccountId(accountId)
    setSelectedMachines(entry?.assigned_machine_ids?.length ? entry.assigned_machine_ids : privateMachines.map(m => m.machine_id))
    setRows(undefined); setError(undefined); setNotice("")
    setView("push")
  }

  function openAddForm(targetReplace?: AccountEntry) {
    setReplaceId(targetReplace?.account_id ?? "")
    setLabelInput(targetReplace?.label ?? "")
    setSetAsDefault(false)
    setFlow(undefined); setSecret(""); setError(undefined); setNotice("")
    setView("add")
  }

  function toggleMachine(machineId: string) {
    setSelectedMachines(prev => prev.includes(machineId) ? prev.filter(id => id !== machineId) : [...prev, machineId])
  }

  const inputLabel = method === "import" ? t("Credential JSON") : method === "setup_token" ? t("Setup token") : t("Callback URL or code")
  const isAuth = method === "device_code" || method === "oauth_pkce"
  const showInput = !isAuth || method === "oauth_pkce" && flow

  return <Modal open onOpenChange={open => { if (!open) close() }} busy={busy}
    title={<span className={styles.modalTitle}><PreviewBrandLogo logo={provider.logo} size={26} />{provider.name}</span>}
    description={t("Subscription accounts") + " · " + provider.service} className={styles.authModal}>
    <div className={styles.form}>
      {disconnected ? <><p>{t("Account disconnected. Cleanup is pending on these machines.")}</p>
        <SyncResults rows={rows} /><Button onClick={close}>{t("Close")}</Button></> : view === "manage" && hasAccounts ? <>
        <div className={styles.toolbarRow}>
          <label className={styles.check}><input type="checkbox" checked={auto} disabled={busy} onChange={event => {
            const next = event.target.checked
            void run(async () => {
              const updated = await api.mutate<Account>(endpoint, { auto_sync: next }, { method: "PATCH" })
              setSaved(updated); setAuto(updated.auto_sync); refresh()
            })
          }} />{t("Auto-sync default account to private machines")}</label>
          <Button size="sm" variant="primary" disabled={busy} onClick={() => openAddForm()}><Plus size={14}/> {t("Add account")}</Button>
        </div>

        <ul className={styles.accountList} aria-label={t("Connected accounts")}>
          {items.map(entry => {
            const title = accountDisplayName(entry)
            const subtitle = entry.account_email && entry.account_email !== title ? entry.account_email : ""
            const assignedCount = entry.assigned_machine_ids?.length ?? 0
            const syncedCount = entry.synced_machine_count ?? 0
            return <li key={entry.account_id} className={styles.accountRow} data-account-id={entry.account_id}>
              <div className={styles.accountHead}>
                <div className={styles.accountInfo}>
                  <strong className={styles.connected} data-connected="true">
                    {title}
                    {entry.is_default && <span className={styles.badge}>{t("Default")}</span>}
                    {entry.plan_label && <span className={styles.metaBadge}>{entry.plan_label}</span>}
                  </strong>
                  <small>
                    {subtitle && <>{subtitle} · </>}
                    {syncedCount > 0 ? `${syncedCount} ${t("synced")}` : t("Not synced yet")}
                    {assignedCount > 0 && ` · ${assignedCount} ${t("pinned")}`}
                  </small>
                </div>
              </div>
              {editingId === entry.account_id ? <div className={styles.inlineEdit}>
                <input value={editingLabel} onChange={e => setEditingLabel(e.target.value)} placeholder={t("Account label (optional)")} maxLength={80} />
                <Button size="sm" variant="primary" disabled={busy} onClick={() => void run(() => saveLabel(entry.account_id))}>{t("Save")}</Button>
                <Button size="sm" variant="ghost" disabled={busy} onClick={() => setEditingId("")}>{t("Cancel")}</Button>
              </div> : confirmDeleteId === entry.account_id ? <div className={styles.inlineConfirm}>
                <span>{t("Disconnect this account and clean machines using it?")}</span>
                <div className={styles.actions}>
                  <Button size="sm" disabled={busy} onClick={() => setConfirmDeleteId("")}>{t("Cancel")}</Button>
                  <Button size="sm" variant="danger" disabled={busy} onClick={() => void run(() => disconnectOne(entry.account_id))}>{t("Disconnect")}</Button>
                </div>
              </div> : <div className={styles.actions}>
                <Button size="sm" disabled={busy} onClick={() => openPushFor(entry.account_id)}>{t("Deploy to machines")}</Button>
                {!entry.is_default && <Button size="sm" disabled={busy} onClick={() => void run(() => setDefaultAccount(entry.account_id))}>{t("Set default")}</Button>}
                <Button size="sm" variant="ghost" disabled={busy} onClick={() => openAddForm(entry)}>{t("Replace token")}</Button>
                <Button size="sm" variant="ghost" disabled={busy} onClick={() => { setEditingId(entry.account_id); setEditingLabel(entry.label ?? "") }}>{t("Rename")}</Button>
                <Button size="sm" variant="ghost" disabled={busy} onClick={() => setConfirmDeleteId(entry.account_id)}>{t("Disconnect")}</Button>
              </div>}
            </li>
          })}
        </ul>

        <SyncResults rows={rows ?? deliveries(account)} />

        {confirmDeleteAll ? <div className={styles.inlineConfirm}>
          <span>{t("Disconnect all subscriptions for this provider and remove credentials from running private machines?")}</span>
          <div className={styles.actions}>
            <Button size="sm" disabled={busy} onClick={() => setConfirmDeleteAll(false)}>{t("Cancel")}</Button>
            <Button size="sm" variant="danger" disabled={busy} onClick={() => void run(disconnectAll)}>{t("Disconnect all")}</Button>
          </div>
        </div> : <div className={styles.footerRow}>
          <Button size="sm" variant="ghost" disabled={busy} onClick={() => setConfirmDeleteAll(true)}>{t("Disconnect all")}</Button>
          <Button size="sm" onClick={close}>{t("Done")}</Button>
        </div>}
      </> : view === "push" && hasAccounts ? <>
        <label className="field">
          <span>{t("Select account to deploy")}</span>
          <select value={pushAccountId} disabled={busy} onChange={event => {
            const nextId = event.target.value
            setPushAccountId(nextId)
            const entry = items.find(i => i.account_id === nextId)
            if (entry?.assigned_machine_ids?.length) setSelectedMachines(entry.assigned_machine_ids)
          }}>
            {items.map(entry => <option key={entry.account_id} value={entry.account_id}>
              {accountDisplayName(entry)}{entry.is_default ? ` (${t("Default")})` : ""}
            </option>)}
          </select>
        </label>

        <div className={styles.machinePicker}>
          <div className={styles.toolbarRow}>
            <span>{t("Target private machines")} ({selectedMachines.length}/{privateMachines.length})</span>
            {privateMachines.length > 0 && <Button size="sm" variant="ghost" disabled={busy} onClick={() =>
              setSelectedMachines(selectedMachines.length === privateMachines.length ? [] : privateMachines.map(m => m.machine_id))
            }>{selectedMachines.length === privateMachines.length ? t("Clear selection") : t("Select all")}</Button>}
          </div>
          {privateMachines.length === 0 ? <p>{t("No private machines available.")}</p> :
            <ul className={styles.pickerList}>{privateMachines.map(machine => {
              const current = items.find(entry =>
                entry.assigned_machine_ids?.includes(machine.machine_id) ||
                entry.synced_machines?.some(m => m.machine_id === machine.machine_id),
              )
              return <li key={machine.machine_id}>
                <label className={styles.check}>
                  <input type="checkbox" checked={selectedMachines.includes(machine.machine_id)} disabled={busy}
                    onChange={() => toggleMachine(machine.machine_id)} />
                  <strong>{machine.name}</strong>
                </label>
                <small>{current ? accountDisplayName(current) : t("Default")}{machine.power_state && machine.power_state !== "running" ? ` · ${machine.power_state}` : ""}</small>
              </li>
            })}</ul>}
        </div>

        <SyncResults rows={rows} />

        <div className={styles.footerRow}>
          <Button size="sm" variant="ghost" disabled={busy} onClick={() => { setRows(undefined); setNotice(""); setView("manage") }}>{t("Back")}</Button>
          <Button size="sm" variant="primary" disabled={busy || !pushAccountId || selectedMachines.length === 0}
            onClick={() => void run(pushToSelected)}>{busy ? t("Working…") : t("Deploy / replace on machines")}</Button>
        </div>
      </> : <>
        {replaceId && <p>{t("Replacing credentials in place for existing account. All machine assignments will be preserved and updated.")}</p>}
        <label className="field">
          <span>{t("Account label (optional)")}</span>
          <input value={labelInput} disabled={busy} onChange={event => setLabelInput(event.target.value)}
            placeholder={t("e.g. Work Pro, Personal Max")} maxLength={80} />
        </label>
        <div className={styles.methods} role="group" aria-label={t("Sign-in method")}>{available.map(item =>
          <button key={item} disabled={busy} type="button" aria-pressed={method === item} onClick={() => {
            if (item === method) return
            setMethod(item); setFlow(undefined); setSecret(""); setError(undefined); setNotice(""); setCopied(false)
          }}>{labels[item]}</button>)}</div>
        <form className={styles.form} onSubmit={event => { event.preventDefault(); void run(submitAdd) }}>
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
          {!hasAccounts ? <label className={styles.check}><input type="checkbox" checked={auto} onChange={event => setAuto(event.target.checked)}/>
            {t("Auto-sync to all private machines")}</label> : !replaceId && <label className={styles.check}>
            <input type="checkbox" checked={setAsDefault} onChange={event => setSetAsDefault(event.target.checked)}/>
            {t("Set as default account")}</label>}
          <div className={styles.footerRow}>
            {hasAccounts ? <Button size="sm" variant="ghost" type="button" disabled={busy} onClick={() => setView("manage")}>{t("Back")}</Button> : <span />}
            {method === "device_code" && flow ? <p role="status">{t("Waiting for authorization…")}</p> :
              <Button variant="primary" type="submit" disabled={Boolean(fixtureScene) || busy || Boolean(showInput && !secret.trim())}>
                {busy ? t("Working…") : showInput ? t(replaceId ? "Replace credentials" : "Connect account") : method === "device_code" ? t("Get device code") : t("Start authorization")}</Button>}
          </div>
        </form>
        {fixtureScene && <p>{t("Connections are unavailable in preview.")}</p>}
      </>}
      {notice && <p role="status">{notice}</p>}<Callout error={error} />
    </div>
  </Modal>
}

type MachineAccount = {
  provider: string; account_connected: boolean; account_id?: string; account_label?: string; account_email?: string
  assignment_mode?: "default" | "account" | "disabled"; assigned_account_id?: string
  synced: boolean; last_error?: string; available_accounts?: AccountOption[]
}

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

  const assign = async (provider: Provider, value: string) => {
    setBusy(provider.id); setError(undefined)
    const body = value === "default"
      ? { mode: "default", sync: true }
      : value === "disabled"
        ? { mode: "disabled", sync: true }
        : { mode: "account", account_id: value.slice("account:".length), sync: true }
    try {
      await api.mutate(endpoint + "/" + provider.id, body, { method: "PUT" })
      refresh()
    } catch (problem) { setError(problem) } finally { setBusy("") }
  }

  return <section className={styles.machinePanel} aria-label={t("Coding agent subscriptions")}>
    <div><span className={styles.eyebrow}>{t("Coding agents")}</span><h2>{t("Machine sign-in")}</h2>
      <p>{t("Choose which subscription account this machine uses, switch accounts at any time, or sync credentials immediately.")}</p></div>
    <div className={styles.machineList}>{providers.map(provider => {
      const item = status.data?.items.find(row => row.provider === provider.id)
      const options = item?.available_accounts ?? []
      const defaultOpt = options.find(opt => opt.is_default) ?? options[0]
      const selectValue = item?.assignment_mode === "disabled"
        ? "disabled"
        : item?.assignment_mode === "account" && item.assigned_account_id
          ? "account:" + item.assigned_account_id
          : "default"
      const activeName = item?.account_label || item?.account_email
      const stateLabel = !item
        ? t(status.error ? "Accounts unavailable" : "Loading")
        : item.assignment_mode === "disabled"
          ? t("Disabled on this machine")
          : item.synced
            ? t("Synced")
            : item.last_error
              ? t("Sync failed")
              : item.account_connected
                ? t("Awaiting sync")
                : t("Not connected")
      return <div key={provider.id} data-machine-agent={provider.id}>
        <PreviewBrandLogo logo={provider.logo} size={22}/>
        <span>
          <strong>{provider.name}</strong>
          <small>{stateLabel}{item?.assignment_mode !== "disabled" && activeName && " · " + activeName}</small>
        </span>
        <div className={styles.machineControls}>
          {options.length > 0 && <select
            aria-label={provider.name + " " + t("Account")}
            className={styles.accountSelect}
            value={selectValue}
            disabled={!canManage || Boolean(busy)}
            onChange={event => void assign(provider, event.target.value)}
          >
            <option value="default">{t("Use default")}{defaultOpt ? ` (${accountDisplayName(defaultOpt)})` : ""}</option>
            {options.map(opt => <option key={opt.account_id} value={"account:" + opt.account_id}>
              {accountDisplayName(opt)}{opt.is_default ? ` · ${t("Default")}` : ""}
            </option>)}
            <option value="disabled">{t("Disable & clear credentials")}</option>
          </select>}
          {options.length > 0 ? (
            <Button size="sm" disabled={!item || !canManage || Boolean(busy) || !running || item.assignment_mode === "disabled"}
              onClick={() => void sync(provider)}>
              {busy === provider.id ? t("Syncing…") : t("Sync")}
            </Button>
          ) : (
            <Button size="sm" disabled={!item || !canManage || Boolean(busy)}
              onClick={() => open(provider, "add")}>
              {t("Connect")}
            </Button>
          )}
        </div>
      </div>
    })}{!running && <p>{t("Start the machine to apply credential changes immediately. Account selections are saved for next start.")}</p>}<Callout error={error ?? status.error}/></div>
  </section>
}
