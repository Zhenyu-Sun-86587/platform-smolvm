import { isAdvancedPage, useAdvancedMode } from "./advanced-mode"
import { friendlyText } from "./display"
import { I18nProvider, LanguageSwitcher, t, useI18n } from "./i18n"
import { ArrowLeft } from "lucide-react"
import { lazy, Suspense, useEffect, useRef, useState } from "react"
import type { FormEvent } from "react"
import { createRoot } from "react-dom/client"
import { PlatformError, terminalStates } from "../../sdk/typescript/src/index"
import type { Control, Machine, Mutation, Operation, Organization, OrganizationRole } from "../../sdk/typescript/src/index"
import { pause } from "../../sdk/typescript/src/transport"
import { api, fixtureHash, fixtureScene, setActiveOrganization, useCollection } from "./api"
import { AgentsPage } from "./AgentSessions"
import { AutomationsPage } from "./Automations"
import { SubscriptionAccounts } from "./AgentAuthModal"
import { ComposioPage } from "./Composio"
import { EnvironmentPage } from "./Environment"
import { ProviderAccounts } from "./ProviderAccounts"
import { DomainsPage } from "./features/machine/DomainsPage"
import { operationAction, operationOutcome } from "./features/operations/OperationResults"
import { Callout, Dialog, isAuthError, segment, str, useRemote } from "./common"
import type { DialogConfig } from "./common"
import { MachineView } from "./machine"
import { System } from "./system"
import type { SystemTab } from "./system"
import { Brand, Shell, SourceLinks } from "./layout"
import { Dashboard, MachineList } from "./machines"
import { Catalog } from "./catalog"
import { VolumeCatalog } from "./volumes"
import { machineHref, pageHref, readRoute } from "./routes"
import type { Route } from "./routes"
import { DetailDrawer, Skeleton } from "./ui"
import { OrganizationSettings } from "./features/settings/OrganizationSettings"
import { OrganizationDefaults, TeamDefaultSnapshot } from "./features/settings/OrganizationDefaults"
import { DeviceAuthorization } from "./features/settings/DeviceAuthorization"
import "./style.css"

const Desktop = lazy(() => import("./Desktop"))
const Terminal = lazy(() => import("./Terminal"))
const operationStorage = fixtureScene ? "sandbox.fixture.operations" : "sandbox.operations"
if (fixtureHash && !location.hash) history.replaceState(history.state, "", fixtureHash)
const machinesRoute = { page: "machines" } as const

type WriteOptions = { revision?: number; method?: string; intent?: Mutation }
type TrackedOptions = { key?: string; intent?: Mutation }
export type Actions = {
  dialog: (config: DialogConfig) => void
  mutate: <T = Operation>(path: string, body?: unknown, options?: WriteOptions) => Promise<T>
  tracked: <T>(action: (intent: Mutation) => Promise<T>, options?: TrackedOptions) => Promise<T>
  runPower: (machineID: string, action: () => Promise<Operation>) => void
  powerPending: ReadonlySet<string>
  refresh: () => void
}

type PlatformControl = Control & { principal?: { username?: string; principal_id?: string; installation_owner?: boolean; organization_role?: OrganizationRole; organization_id?: string; scope?: { access: string; machine_id?: string } } }
type GlobalRoute = Extract<Route, { action?: "new" }>
type View = { at: Route; background: GlobalRoute }
const isGlobal = (route: Route): route is GlobalRoute =>
  route.page !== "machine" && route.page !== "terminal" && route.page !== "desktop" && route.page !== "authorize-device"
const initialView = (): View => {
  const at = readRoute(location.hash || fixtureHash || "")
  return { at, background: isGlobal(at) ? at : machinesRoute }
}

function restoreOperations(): string[] {
  try {
    const value: unknown = JSON.parse(sessionStorage.getItem(operationStorage) ?? "[]")
    if (Array.isArray(value)) return value.filter((id): id is string => typeof id === "string")
  } catch {}
  return []
}

function Login({ ready }: { ready: () => void }) {
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const form = new FormData(event.currentTarget)
    setBusy(true)
    setError(undefined)
    try {
      await api.login(str(form, "username"), str(form, "password"))
      ready()
    } catch (error) {
      setError(error)
    } finally {
      setBusy(false)
    }
  }
  return <main className="login"><section><header className="login-brand"><Brand /><LanguageSwitcher /></header><h1>{t("Sign in")}</h1><form onSubmit={submit}>
    <label className="field"><span>{t("Username")}</span><input name="username" autoComplete="username" autoFocus required /></label>
    <label className="field"><span>{t("Password")}</span><input name="password" type="password" autoComplete="current-password" required /></label>
    <Callout error={error} /><button className="primary" disabled={busy}>{busy ? t("Signing in…") : t("Sign in")}</button>
  </form><SourceLinks /></section></main>
}

const mayHaveEffect = (error: unknown) => !(error instanceof PlatformError) ||
  error.detail.effect === "unknown" || error.detail.effect === "partial" || error.detail.effect === "applied" ||
  Boolean(error.detail.operation_id) || error.detail.retry === "verify_original_intent" || error.status >= 500 || error.status === 408

function needsOperationFeedback(operation: Operation) {
  return terminalStates.has(operation.state) && (operation.state === "failed" || operation.state === "recovery_required" ||
    operation.effect === "partial" || operation.effect === "unknown" || operation.result?.status === "requires_restart")
}

function JoinOrganization({ token }: { token: string }) {
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const [accepted, setAccepted] = useState(false)
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const form = new FormData(event.currentTarget)
    setBusy(true)
    setError(undefined)
    try {
      const password = str(form, "password")
      const identity = await api.acceptOrganizationInvitation(token, password)
      setAccepted(true)
      await api.login(identity.username, password)
      await api.selectOrganization(identity.organization_id)
      location.hash = "#/machines"
      location.reload()
    } catch (error) { setError(error) } finally { setBusy(false) }
  }
  return <main className="login"><section><Brand /><h1>{t("Join organization", "加入组织")}</h1>
    {accepted ? <>
      <p>{t("Invitation accepted.", "已接受邀请。")}</p>
      <Callout error={error} />
      <a href="#/dashboard" onClick={() => { location.hash = "#/dashboard"; location.reload() }}>{t("Continue to workspace", "进入工作区")}</a>
    </> : <form onSubmit={submit}>
      <label className="field"><span>{t("Choose a password, or enter the password for your existing account", "设置密码，或输入已有账号的密码")}</span>
        <input name="password" type="password" autoComplete="current-password" required maxLength={1024} autoFocus />
      </label>
      <Callout error={error} />
      <button className="primary" disabled={busy}>{t("Accept invitation", "接受邀请")}</button>
    </form>}
  </section></main>
}

function App() {
  useI18n()
  const advanced = useAdvancedMode()
  const [{ at, background }, setView] = useState(initialView)
  const [auth, setAuth] = useState<"checking" | "signed_in" | "signed_out">("checking")
  const [sessionError, setSessionError] = useState<unknown>()
  const [revision, setRevision] = useState(0)
  const [control, setControl] = useState<PlatformControl>()
  const organizations = useCollection<Organization>(auth === "signed_in" && !fixtureScene ? "organizations" : "", revision)
  const org = organizations.items?.find(item => item.organization_id === control?.principal?.organization_id)
  async function selectOrganization(id: string) {
    try {
      await api.selectOrganization(id)
      setActiveOrganization(id)
      try { sessionStorage.removeItem(operationStorage) } catch {}
      location.hash = "#/machines"
      location.reload()
    } catch (error) { setSessionError(error) }
  }
  const [config, setDialog] = useState<DialogConfig>()
  const [operationIssue, setOperationIssue] = useState<Operation>()
  const powerRequests = useRef(new Set<string>())
  const [powerPending, setPowerPending] = useState<ReadonlySet<string>>(powerRequests.current)
  const [powerError, setPowerError] = useState<unknown>()
  const [operationReadError, setOperationReadError] = useState<unknown>()
  const [ops, setOps] = useState<string[]>(restoreOperations)
  const [streamError, setStreamError] = useState<unknown>()
  const streamID = useRef("")
  const intents = useRef(new Map<string, Promise<Mutation>>())
  const watching = useRef(new Map<string, AbortController>())
  const latestOperation = useRef("")
  const session = useRef<AbortController | undefined>(undefined)
  const refresh = () => setRevision(value => value + 1)

  useEffect(() => {
    const update = () => {
      setDialog(undefined)
      const next = readRoute(location.hash || fixtureHash || "")
      setView(previous => ({
        at: next,
        background: isGlobal(next) ? next : previous.background,
      }))
    }
    window.addEventListener("hashchange", update)
    return () => window.removeEventListener("hashchange", update)
  }, [])
  useEffect(() => { window.scrollTo(0, 0) }, [background.page])

  useEffect(() => {
    if (auth !== "checking") return
    const abort = new AbortController()
    api.control(abort.signal).then(result => {
      setActiveOrganization((result as PlatformControl).principal?.organization_id)
      setControl(result)
      setAuth("signed_in")
      setSessionError(undefined)
    }).catch(error => {
      if (abort.signal.aborted) return
      if (isAuthError(error)) { setActiveOrganization(undefined); setAuth("signed_out") }
      else setSessionError(error)
    })
    return () => abort.abort()
  }, [auth])

  // A long-lived console also needs to see maintenance changes and worker recovery.
  useEffect(() => {
    if (auth !== "signed_in") return
    const abort = new AbortController()
    let pending = false
    const update = async () => {
      if (pending || document.visibilityState !== "visible") return
      pending = true
      try {
        const latest = await api.control(abort.signal)
        if (!abort.signal.aborted) setControl(latest)
      } catch (error) {
        if (!abort.signal.aborted && isAuthError(error)) setAuth("signed_out")
      } finally {
        pending = false
      }
    }
    const timer = window.setInterval(update, 30000)
    document.addEventListener("visibilitychange", update)
    return () => {
      abort.abort()
      window.clearInterval(timer)
      document.removeEventListener("visibilitychange", update)
    }
  }, [auth])

  useEffect(() => {
    if (auth !== "signed_in") return
    const abort = new AbortController()
    let updateTimer: ReturnType<typeof setTimeout> | undefined
    let timer: ReturnType<typeof setTimeout> | undefined
    let interrupted = false
    const onOpen = () => {
      if (abort.signal.aborted) return
      interrupted = false
      setStreamError(undefined)
    }
    const read = async () => {
      try {
        for await (const event of api.events(streamID.current, abort.signal, onOpen)) {
          if (event.id) streamID.current = event.id
          updateTimer ??= setTimeout(() => { updateTimer = undefined; refresh() }, 240)
        }
      } catch (error) {
        if (abort.signal.aborted) return
        if (isAuthError(error)) { setAuth("signed_out"); return }
        if (error instanceof PlatformError && [409, 410].includes(error.status)) {
          streamID.current = ""
          refresh()
        } else {
          // A transient interruption can recover on the next connection without a banner.
          if (interrupted) setStreamError(error)
          interrupted = true
        }
      }
      if (!abort.signal.aborted) timer = setTimeout(read, 2000)
    }
    void read()
    return () => { abort.abort(); clearTimeout(timer); clearTimeout(updateTimer) }
  }, [auth])

  useEffect(() => {
    if (auth !== "signed_in") return
    const active = watching.current
    const pending = intents.current
    const abort = new AbortController()
    session.current = abort
    return () => {
      abort.abort()
      for (const observe of active.values()) observe.abort()
      active.clear()
      pending.clear()
      latestOperation.current = ""
    }
  }, [auth])

  const machines = useCollection<Machine>(auth === "signed_in" ? "machines" : "", revision)
  const selectedId = isGlobal(at) ? undefined : at.id
  const match = useRemote<Machine>(auth === "signed_in" && selectedId ? "machines/" + segment(selectedId) : "", revision)
  useEffect(() => {
    if (isAuthError(machines.error) || isAuthError(match.error)) setAuth("signed_out")
  }, [machines.error, match.error])

  const track = <T,>(result: T) => {
    if (result && typeof result === "object" && "operation_id" in result && typeof result.operation_id === "string") {
      const id = result.operation_id
      if (latestOperation.current !== id) {
        setOperationIssue(undefined)
        setOperationReadError(undefined)
      }
      latestOperation.current = id
      setOps(previous => {
        const next = [id, ...previous.filter(item => item !== id)].slice(0, 40)
        try { sessionStorage.setItem(operationStorage, JSON.stringify(next)) } catch {}
        return next
      })
      if ("state" in result && needsOperationFeedback(result as unknown as Operation)) {
        setOperationIssue(result as unknown as Operation)
      }
      if (!watching.current.has(id)) {
        const abort = new AbortController()
        watching.current.set(id, abort)
        const observe = async () => {
          while (!abort.signal.aborted) {
            try {
              await api.waitOperation(id, {
                signal: abort.signal, timeoutMs: 0,
                onUpdate: operation => {
                  if (!abort.signal.aborted && latestOperation.current === id) {
                    if (needsOperationFeedback(operation)) setOperationIssue(operation)
                    setOperationReadError(undefined)
                  }
                },
              })
              if (!abort.signal.aborted) refresh()
              return
            } catch (error) {
              if (abort.signal.aborted) return
              if (isAuthError(error)) { setAuth("signed_out"); return }
              if (latestOperation.current === id) setOperationReadError(error)
              if (error instanceof PlatformError && error.status > 0 && error.status < 500 &&
                error.status !== 408 && error.status !== 429) return
            }
            await pause(2500, abort.signal).catch(() => {})
          }
        }
        void observe().finally(() => {
          if (watching.current.get(id) === abort) watching.current.delete(id)
        })
      }
    }
    refresh()
    return result
  }

  const send = async <T,>(run: (intent: Mutation) => Promise<T>, key?: string, explicit?: Mutation) => {
    const startedIn = session.current
    const pending = intents.current
    const original = key === undefined ? undefined : pending.get(key)
    const intent = explicit ? Promise.resolve(explicit) : original ?? api.intent()
    if (key !== undefined && !explicit && !original) pending.set(key, intent)
    const forget = () => {
      if (key !== undefined && pending.get(key) === intent) pending.delete(key)
    }
    let mutation: Mutation
    try {
      mutation = await intent
    } catch (error) {
      forget()
      if (isAuthError(error)) setAuth("signed_out")
      throw error
    }
    try {
      startedIn?.signal.throwIfAborted()
      const result = await run(mutation)
      forget()
      return startedIn?.signal.aborted ? result : track(result)
    } catch (error) {
      if (!mayHaveEffect(error)) forget()
      if (!startedIn?.signal.aborted && isAuthError(error)) setAuth("signed_out")
      if (!startedIn?.signal.aborted && error instanceof PlatformError && error.operationId && error.effect === "unknown") {
        track({ operation_id: error.operationId })
      }
      throw error
    }
  }
  const actions: Actions = {
    dialog: setDialog,
    mutate: <T,>(path: string, body: unknown = {}, options?: WriteOptions) => send(
      intent => api.mutate<T>(path, body, { ...options, intent }),
      JSON.stringify([options?.method ?? "POST", path, options?.revision, body]), options?.intent,
    ),
    tracked: <T,>(action: (intent: Mutation) => Promise<T>, options?: TrackedOptions) =>
      send(action, options?.key === undefined ? undefined : "tracked:" + options.key, options?.intent),
    runPower(machineID, action) {
      if (powerRequests.current.has(machineID)) return
      const startedIn = session.current
      powerRequests.current.add(machineID)
      setPowerPending(new Set(powerRequests.current))
      setPowerError(undefined)
      void action().catch(error => {
        if (!startedIn?.signal.aborted) setPowerError(error)
      }).finally(() => {
        powerRequests.current.delete(machineID)
        setPowerPending(new Set(powerRequests.current))
      })
    },
    powerPending,
    refresh,
  }

  const invitation = location.hash.startsWith("#/join-organization?")
    ? new URLSearchParams(location.hash.split("?")[1]).get("token") : null
  if (invitation) return <JoinOrganization key={invitation} token={invitation} />

  if (auth === "checking") return <main className="login"><section><Brand /><p>{t("Connecting to platform")}</p><Callout error={sessionError} />
    {sessionError ? <button onClick={() => location.reload()}>{t("Try again")}</button> : null}
  </section></main>
  if (auth === "signed_out") return <Login ready={() => { streamID.current = ""; setAuth("checking") }} />

  if (at.page === "authorize-device") return <DeviceAuthorization key={at.id + at.code} id={at.id} code={at.code} />

  const signOut = () => {
    api.logout().then(() => {
      streamID.current = ""
      try { sessionStorage.removeItem(operationStorage) } catch {}
      setOps([])
      setOperationIssue(undefined)
      setOperationReadError(undefined)
      setDialog(undefined)
      setStreamError(undefined)
      setPowerError(undefined)
      setActiveOrganization(undefined)
      setAuth("signed_out")
    }).catch(setSessionError)
  }
  const dialog = config && <Dialog config={config} close={() => setDialog(undefined)} />
  if (at.page === "terminal" || at.page === "desktop") {
    const title = at.page === "desktop" ? t("Desktop") : t("Terminal")
    return <main className="standalone-console" data-desktop={at.page === "desktop"} data-app-shortcuts="off">
      {!match.data && <header className="console-page-header">
        <a className="console-return" href={machineHref(at.id)}><ArrowLeft size={16} /> {t("Back to machine")}</a>
        <strong>{title}</strong>
      </header>}
      <Callout error={match.error} />
      {!match.data && !match.error && <Skeleton className="h-24" />}
      {match.data && <Suspense fallback={<p className="empty">{t("Loading")} {title.toLowerCase()}…</p>}>
        {at.page === "desktop" ? <Desktop key={at.id} machine={match.data} revision={revision} />
          : <Terminal actions={actions} key={at.id + "/" + (at.execId ?? "")} execId={at.execId} machine={match.data} />}
      </Suspense>}
      {dialog}
    </main>
  }

  const page = !advanced && isAdvancedPage(background.page) ? "settings" : background.page
  const catalog = page === "snapshots" || page === "tasks" || page === "networking" ? page : undefined
  const system = page === "operations" || page === "settings" || page === "diagnostics" || page === "templates" ||
    page === "backups" || page === "api-keys" ||
    fixtureScene && (page === "agents" || page === "domains" || page === "environment")
    ? page as SystemTab : undefined
  const machineProps = { principal: control?.principal?.principal_id, rows: machines.items, error: machines.error, actions, revision, defaultBoot: control?.default_boot_mode,
    create: background.action === "new" && at.page !== "machine" }
  const accountScope = control?.principal?.scope
  const managesWorkspace = Boolean(fixtureScene || accountScope?.access === "manage" && !accountScope.machine_id)
  const restartRequired = operationIssue?.state === "succeeded" && operationIssue.effect === "applied" &&
    operationIssue.result?.status === "requires_restart"
  const operationFeedback = <>
    <Callout error={operationReadError} />
    <Callout error={powerError} />
    {operationIssue && <div className={`${restartRequired ? "feature-status" : "callout"} operation-feedback`} role={restartRequired ? "status" : "alert"}>
      <strong>{operationAction(operationIssue.kind)}</strong>
      <span>{restartRequired ? t("Resource changes require restart") : operationOutcome(operationIssue)}</span>
      {operationIssue.error?.message && <span>{friendlyText(operationIssue.error.message)}</span>}
      {advanced && <a href={`#/operations/${segment(operationIssue.operation_id)}`}>{t("View operation", "查看操作")}</a>}
      <button type="button" aria-label={t("Dismiss operation")} onClick={() => {
        latestOperation.current = ""; setOperationIssue(undefined); setOperationReadError(undefined)
      }}>×</button>
    </div>}
  </>
  return <Shell page={page} machines={machines.items} runtime={control?.runtime_version} ready={control?.runtime_ready}
    username={control?.principal?.username} organizations={organizations.items} organization={org} selectOrganization={selectOrganization} signOut={signOut} revision={revision}>
    {({ onSearch }) => <SubscriptionAccounts canManage={managesWorkspace} revision={revision} machines={machines.items}
      active={!accountScope?.machine_id && (page === "dashboard" || page === "integrations" || at.page === "machine" && at.tab === "agents")}>
      {control?.maintenance && <div className="callout" role="status"><strong>{t("Maintenance mode")}</strong></div>}
      <Callout error={sessionError ?? organizations.error ?? streamError} />
      {at.page !== "machine" && operationFeedback}
      {page === "dashboard" && <Dashboard {...machineProps} onSearch={onSearch} username={control?.principal?.username} />}
      {page === "machines" && <MachineList {...machineProps} />}
      {catalog && <><Callout error={machines.error} /><Catalog key={catalog} page={catalog} machines={machines.items} actions={actions} revision={revision} /></>}
      {page === "volumes" && <VolumeCatalog machines={machines.items} actions={actions} revision={revision} />}
      {page === "agents" && !fixtureScene && <><Callout error={machines.error} /><AgentsPage machines={machines.items} revision={revision} /></>}
      {page === "automations" && <AutomationsPage actions={actions} machines={machines.items} revision={revision} selectedId={background.id} />}
      {page === "domains" && !fixtureScene && <DomainsPage machines={machines.items} error={machines.error}
        machineId={background.id} actions={actions} revision={revision} />}
      {page === "environment" && !fixtureScene && <EnvironmentPage actions={actions} revision={revision} machines={machines.items} />}
      {page === "integrations" && (background.id ?
        <ProviderAccounts key={background.id} initial={background.id} actions={actions} revision={revision} machines={machines.items} /> :
        <ComposioPage actions={actions} revision={revision} machines={machines.items}
          admin={managesWorkspace} />)}
      {system === "settings" && !fixtureScene && background.id !== "platform" &&
        <OrganizationSettings key={org?.organization_id + "/" + (background.id ?? "")}
          org={org} tab={background.id} principal={control?.principal?.principal_id} canWrite={managesWorkspace}
          platformAdmin={Boolean(control?.principal?.installation_owner)} actions={actions} revision={revision}
          defaults={selected => <OrganizationDefaults organization={selected.organization_id}
            role={managesWorkspace ? selected.role : "member"} revision={revision} actions={actions} />}
          teamSettings={(selected, team, editable) => <TeamDefaultSnapshot organization={selected.organization_id}
            team={team.team_id} editable={editable} revision={revision} actions={actions} />} />}
      {system && (fixtureScene || system !== "settings" || background.id === "platform" && control?.principal?.installation_owner) && <System machines={machines.items} key={system} tab={system} id={background.id} actions={actions} revision={revision}
        operationIds={ops} create={background.action === "new"}
        platformAdmin={Boolean(fixtureScene || control?.principal?.installation_owner)}
        platformBackupAccess={managesWorkspace && Boolean(control?.principal?.installation_owner)}
        organizationBackupAccess={managesWorkspace && Boolean(org && org.role !== "member")} />}
      <DetailDrawer open={at.page === "machine"} onOpenChange={open => { if (!open) location.hash = pageHref(page, background.id) }}
        title={match.data?.name ?? t("Machine details")}>
        {at.page === "machine" && operationFeedback}
        <Callout error={match.error} />
        {!match.data && !match.error && <Skeleton className="h-24" />}
        {at.page === "machine" && match.data &&
          <MachineView key={match.data.machine_id} machine={match.data} tab={at.tab} detailId={at.detailId} openWeb={at.openWeb}
            savedFiles={at.savedFiles} principal={control?.principal?.principal_id} actions={actions} revision={revision} />}
      </DetailDrawer>
      {dialog}
    </SubscriptionAccounts>}
  </Shell>
}

createRoot(document.getElementById("root")!).render(<I18nProvider><App /></I18nProvider>)
