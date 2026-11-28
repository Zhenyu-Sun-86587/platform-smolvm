import { useState } from "react"
import type { Machine } from "../../sdk/typescript/src/index"
import { api, Callout, label, Section, segment, State, str, time, useRemote } from "./common"
import type { Actions } from "./main"
import { Button, Skeleton } from "./ui"

const providers = {
  github: { kind: "git", name: "GitHub" },
  codex: { kind: "model", name: "Codex" },
  claude: { kind: "model", name: "Claude" },
  antigravity: { kind: "model", name: "Antigravity" },
} as const

type Provider = keyof typeof providers
type Account = {
  account_id: string
  alias: string
  auth_type: "api_key" | "personal_token" | "oauth"
  status: "ready" | "configured" | "expired" | "reauth_required"
  revision: number
  version: number
  identity?: string
  commit_name?: string
  commit_email?: string
  expires_at?: string
  scopes: string[]
}
type Selection = {
  mode: "account" | "guest" | "inherit"
  account_id?: string
  revision: number
  effective?: { source: "guest" | "default" | "machine"; account?: Account }
}
type Capability = {
  auth_types: Account["auth_type"][]
  browser_login: "configured" | "configuration_required" | "guest"
  managed_use: string
  managed_subscription?: string
  refresh: string
  message?: string
}
type Login = {
  login_id: string
  status: "pending" | "exchanging" | "complete" | "cancelled" | "failed" | "expired" | "reauth_required"
  authorization_url?: string
  expires_at: string
}
type Props = { actions: Actions; revision: number; machines?: Machine[] }

const accountStatus: Record<Account["status"], string> = {
  ready: "Authorized",
  configured: "Stored · verification pending",
  expired: "Expired",
  reauth_required: "Reauthorization required",
}

function browserURL(login: Login) {
  try {
    const url = new URL(login.authorization_url ?? "")
    if (url.origin === "https://github.com" && url.pathname === "/login/oauth/authorize" && !url.username && !url.password)
      return url.href
  } catch {}
}

export function ProviderAccounts(props: Props) {
  const [provider, setProvider] = useState<Provider>("github")
  return <Section title="Provider accounts">
    <label className="field"><span>Provider</span><select value={provider} onChange={event => setProvider(event.target.value as Provider)}>
      {Object.entries(providers).map(([value, entry]) => <option key={value} value={value}>{entry.name}</option>)}
    </select></label>
    <ProviderDetails key={provider} provider={provider} {...props} />
  </Section>
}

function ProviderDetails({ provider, actions, revision, machines }: Props & { provider: Provider }) {
  const { kind, name } = providers[provider]
  const path = `credential-accounts/${kind}/${provider}`
  const loginPath = path + "/oauth-logins"
  const capability = useRemote<Capability>(path + "/capabilities", revision)
  const accounts = useRemote<{ accounts: Account[] }>(path, revision)
  const [machine, setMachine] = useState("")
  const selectionPath = (machine ? `machines/${segment(machine)}/` : "") + `credential-account-selections/${kind}/${provider}`
  const selection = useRemote<Selection>(selectionPath, revision)
  const [login, setLogin] = useState<Login>()
  const [loginError, setLoginError] = useState<unknown>()
  const [checking, setChecking] = useState(false)
  const oauthEnabled = capability.data?.browser_login === "configured"
  const native = provider === "github"
    ? "Managed Git applies to GitHub HTTPS. Select Guest login to use the Guest’s Git configuration. gh also honors explicit tokens and an existing native login."
    : "Guest login keeps its own credentials. Managed selection uses a session account, machine account, or installation default. Explicit provider environment keys take priority in managed mode."

  const edit = (account?: Account) => actions.dialog({
    title: account ? `Edit ${account.alias}` : `Add ${name} account`,
    submit: account ? "Save" : "Add",
    fields: [
      { name: "alias", label: "Alias", value: account?.alias, required: true },
      ...(provider === "github" ? [
        { name: "commit_name", label: "Git commit name", value: account?.commit_name },
        { name: "commit_email", label: "Git commit email", value: account?.commit_email },
      ] : []),
      ...(account?.auth_type === "oauth" ? [] : [
        { name: "token", label: kind === "git" ? "Personal token" : "API key", type: "password" as const, required: !account },
        { name: "expires_at", label: "Credential expiry", note: "Optional RFC 3339 timestamp for the new credential." },
      ]),
    ],
    act: async form => {
      const token = str(form, "token")
      const expiry = str(form, "expires_at").trim()
      if (expiry && (!token || !Number.isFinite(Date.parse(expiry)))) throw new Error("Enter a new credential and an RFC 3339 expiry.")
      const body = {
        alias: str(form, "alias").trim(), commit_name: str(form, "commit_name").trim() || undefined,
        commit_email: str(form, "commit_email").trim() || undefined, token: token || undefined, expires_at: expiry || undefined,
      }
      const endpoint = account ? path + "/" + segment(account.account_id) : path
      await actions.tracked(intent => api.mutate(endpoint, body, {
        method: account ? "PUT" : "POST", revision: account?.revision, intent,
      }))
    },
  })
  const startLogin = (account?: Account) => actions.dialog({
    title: account ? `Reauthorize ${account.alias}` : "Connect GitHub",
    submit: "Start authorization",
    fields: account ? [] : [{ name: "alias", label: "Alias", required: true }],
    act: async form => {
      const data = await actions.mutate<Login>(loginPath, account
        ? { alias: "", account_id: account.account_id, revision: account.revision }
        : { alias: str(form, "alias").trim() })
      setLoginError(undefined)
      setLogin(data)
    },
  })
  const checkLogin = async () => {
    if (!login) return
    setChecking(true)
    setLoginError(undefined)
    try {
      const data = await api.get<Login>(loginPath + "/" + segment(login.login_id))
      setLogin({ ...data, authorization_url: data.status === "pending" ? login.authorization_url : undefined })
      actions.refresh()
    } catch (error) {
      setLoginError(error)
    } finally {
      setChecking(false)
    }
  }
  const changeSelection = (saved: Selection) => actions.dialog({
    title: machine ? "Change machine account" : "Change installation default",
    submit: "Save selection",
    fields: [{ name: "account", label: "Account", value: saved.account_id ?? saved.mode, options: [
      { value: "inherit", label: machine ? "Inherit installation default" : "No installation default" },
      ...(machine ? [{ value: "guest", label: "Guest login" }] : []),
      ...(accounts.data?.accounts ?? []).map(account => ({ value: account.account_id, label: account.alias })),
    ] }],
    act: form => {
      const value = str(form, "account")
      const mode = value === "inherit" || value === "guest" ? value : "account"
      return actions.mutate(selectionPath, { mode, account_id: mode === "account" ? value : undefined, revision: saved.revision },
        { method: "PUT", revision: saved.revision || undefined })
    },
  })
  const authorize = login?.status === "pending" ? browserURL(login) : undefined

  return <>
    <Callout error={capability.error ?? accounts.error} />
    {!capability.data && !capability.error && <Skeleton className="h-24" />}
    {capability.data && <>
      <p>{native}</p>
      <p>{capability.data.message} {oauthEnabled && "Browser authorization is configured. Refresh is available when GitHub issues a refresh token."}</p>
      <div className="actions">
        <Button variant="secondary" disabled={!capability.data.auth_types.some(type => type === "personal_token" || type === "api_key")}
          onClick={() => edit()}>{kind === "git" ? "Add personal token" : "Add API key"}</Button>
        {kind === "git" && <Button disabled={!oauthEnabled} onClick={() => startLogin()}>Connect GitHub</Button>}
      </div>
    </>}
    <Callout error={loginError} />
    {login && <div className="row" role="status">
      <strong>GitHub authorization</strong><State value={login.status} />
      {authorize && <a href={authorize} target="_blank" rel="noopener noreferrer">Open GitHub authorization</a>}
      {(login.status === "pending" || login.status === "exchanging") && <Button variant="secondary"
        disabled={checking} onClick={() => void checkLogin()}>Check status</Button>}
    </div>}
    {accounts.data?.accounts.length === 0 && <p>No {name} accounts.</p>}
    <div className="rows">{accounts.data?.accounts.map(account => <div className="row" key={account.account_id}>
      <strong>{account.alias}</strong><span>{label(account.auth_type)}</span><span>{accountStatus[account.status]}</span>
      {account.identity && <span>GitHub login {account.identity}</span>}
      {(account.commit_name || account.commit_email) && <span>Commit identity {[account.commit_name, account.commit_email].filter(Boolean).join(" · ")}</span>}
      {account.scopes.length > 0 && <span>{account.scopes.join(", ")}</span>}
      {account.expires_at && <span>Expires {time(account.expires_at)}</span>}
      <Button variant="secondary" onClick={() => edit(account)}>
        {account.auth_type === "oauth" ? "Edit" : "Edit or rotate"}
      </Button>
      {account.auth_type === "oauth" && <Button variant="secondary" disabled={!oauthEnabled} onClick={() => startLogin(account)}>Reauthorize</Button>}
      <Button variant="secondary" onClick={() => actions.dialog({
        title: `Remove ${account.alias}`, submit: "Remove", destructive: true,
        description: "Machines explicitly using this account will switch to Guest login.",
        act: () => actions.mutate(path + "/" + segment(account.account_id), {}, { method: "DELETE", revision: account.revision }),
      })}>Remove</Button>
    </div>)}</div>
    <label className="field"><span>Account selection</span><select value={machine} onChange={event => setMachine(event.target.value)}>
      <option value="">Installation default</option>
      {machines?.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
    </select></label>
    <Callout error={selection.error} />
    {selection.data && <div className="row">
      <span>{selection.data.effective?.account
        ? `${selection.data.effective.account.alias} · ${label(selection.data.effective.source)}`
        : selection.data.effective?.source === "guest" ? "Guest login" : label(selection.data.mode)}</span>
      <Button variant="secondary" onClick={() => changeSelection(selection.data!)}>Change selection</Button>
    </div>}
  </>
}
