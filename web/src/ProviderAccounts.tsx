import { t } from "./i18n"
import { useState } from "react"
import { KeyRound } from "lucide-react"
import type { Machine } from "../../sdk/typescript/src/index"
import { api, Callout, label, Section, segment, State, str, time, useRemote } from "./common"
import type { Actions } from "./main"
import { Button, EmptyState, Skeleton } from "./ui"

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

const accountStatus: Record<Account["status"], [string, string]> = {
  ready: ["Authorized", "已授权"],
  configured: ["Stored · verification pending", "已保存，待验证"],
  expired: ["Expired", "已过期"],
  reauth_required: ["Reauthorization required", "需要重新授权"],
}

const providerMessages: Record<string, string> = {
  "Managed API keys use a private Codex profile and require the supported Guest CLI.": "托管 API 密钥使用独立的 Codex 配置，客户机中需安装受支持的 CLI。",
  "Managed API keys require the official Claude Agent SDK bridge. Claude.ai subscription sign-in is available through the native Guest client.": "托管 API 密钥需要官方 Claude Agent SDK 桥接程序。Claude.ai 订阅账户可在客户机中登录。",
  "Managed Gemini API keys require the Antigravity ACP bridge. Native Guest sign-in uses the provider's local credential store.": "托管 Gemini API 密钥需要 Antigravity ACP 桥接程序。客户机内登录时使用服务商的本地凭据库。",
  "GitHub OAuth requires a client ID, a client secret file and a public HTTPS callback": "GitHub OAuth 需要客户端 ID、密钥文件和可公开访问的 HTTPS 回调地址。",
}

function browserURL(login: Login) {
  try {
    const url = new URL(login.authorization_url ?? "")
    if (url.origin === "https://github.com" && url.pathname === "/login/oauth/authorize" && !url.username && !url.password)
      return url.href
  } catch {}
}

export function ProviderAccounts(props: Props & { initial?: string }) {
  const [provider, setProvider] = useState<Provider>(props.initial && Object.hasOwn(providers, props.initial) ? props.initial as Provider : "github")
  return <Section title={t("Provider accounts", "服务商账户")}>
    <label className="field"><span>{t("Provider", "服务商")}</span><select value={provider} onChange={event => setProvider(event.target.value as Provider)}>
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
    ? t("Managed Git applies to GitHub HTTPS. Select Guest login to use the Guest’s Git configuration. gh also honors explicit tokens and an existing native login.", "托管 Git 适用于 GitHub HTTPS。选择客户机登录即可使用机器内的 Git 配置。gh 也支持手动设置的令牌和已有的登录凭据。")
    : t("Guest login keeps its own credentials. Managed selection uses a session account, machine account, or installation default. Explicit provider environment keys take priority in managed mode.", "客户机登录使用机器内的凭据。托管模式按会话、机器、平台默认账户的顺序选择凭据，环境变量中显式设置的服务商密钥优先。")

  const edit = (account?: Account) => actions.dialog({
    title: account ? t(`Edit ${account.alias}`, `编辑 ${account.alias}`) : t(`Add ${name} account`, `添加 ${name} 账户`),
    submit: account ? t("Save", "保存") : t("Add", "添加"),
    fields: [
      { name: "alias", label: t("Alias", "别名"), value: account?.alias, required: true },
      ...(provider === "github" ? [
        { name: "commit_name", label: t("Git commit name", "Git 提交者姓名"), value: account?.commit_name },
        { name: "commit_email", label: t("Git commit email", "Git 提交者邮箱"), value: account?.commit_email },
      ] : []),
      ...(account?.auth_type === "oauth" ? [] : [
        { name: "token", label: kind === "git" ? t("Personal token", "个人令牌") : t("API key", "API 密钥"), type: "password" as const, required: !account },
        { name: "expires_at", label: t("Credential expiry", "凭据到期时间"), note: t("Optional RFC 3339 timestamp for the new credential.", "选填，使用 RFC 3339 格式填写新凭据的到期时间。") },
      ]),
    ],
    act: async form => {
      const token = str(form, "token")
      const expiry = str(form, "expires_at").trim()
      if (expiry && (!token || !Number.isFinite(Date.parse(expiry)))) throw new Error(t("Enter a new credential and an RFC 3339 expiry.", "请输入新凭据，并使用 RFC 3339 格式填写到期时间。"))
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
    title: account ? t(`Reauthorize ${account.alias}`, `重新授权 ${account.alias}`) : t("Connect GitHub", "连接 GitHub"),
    submit: t("Start authorization", "开始授权"),
    fields: account ? [] : [{ name: "alias", label: t("Alias", "别名"), required: true }],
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
    title: machine ? t("Change machine account", "更改机器账户") : t("Change installation default", "更改平台默认账户"),
    submit: t("Save selection", "保存选择"),
    fields: [{ name: "account", label: t("Account", "账户"), value: saved.account_id ?? saved.mode, options: [
      { value: "inherit", label: machine ? t("Inherit installation default", "沿用平台默认账户") : t("No installation default", "不设置默认账户") },
      ...(machine ? [{ value: "guest", label: t("Guest login", "客户机登录") }] : []),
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
      {(capability.data.message || oauthEnabled) && <p>{capability.data.message && t(capability.data.message, providerMessages[capability.data.message])} {oauthEnabled && t("Browser authorization is configured. Refresh is available when GitHub issues a refresh token.", "浏览器授权已配置。GitHub 签发刷新令牌后，即可自动续期。")}</p>}
      <div className="actions">
        <Button variant="secondary" disabled={!capability.data.auth_types.some(type => type === "personal_token" || type === "api_key")}
          onClick={() => edit()}>{kind === "git" ? t("Add personal token", "添加个人令牌") : t("Add API key", "添加 API 密钥")}</Button>
        {kind === "git" && <Button disabled={!oauthEnabled} onClick={() => startLogin()}>{t("Connect GitHub", "连接 GitHub")}</Button>}
      </div>
    </>}
    <Callout error={loginError} />
    {login && <div className="row" role="status">
      <strong>{t("GitHub authorization", "GitHub 授权")}</strong><State value={login.status} />
      {authorize && <a href={authorize} target="_blank" rel="noopener noreferrer">{t("Open GitHub authorization", "前往 GitHub 授权")}</a>}
      {(login.status === "pending" || login.status === "exchanging") && <Button variant="secondary"
        disabled={checking} onClick={() => void checkLogin()}>{t("Check status", "检查状态")}</Button>}
    </div>}
    {accounts.data?.accounts.length === 0 && <EmptyState icon={<KeyRound size={17} />}
      title={t(`No ${name} accounts`, `暂无 ${name} 账户`)}
      description={t("Add an account to use it by default or assign it to a machine.", "添加账户后，可将其设为默认账户或分配给特定机器。")} />}
    <div className="rows">{accounts.data?.accounts.map(account => <div className="row" key={account.account_id}>
      <strong>{account.alias}</strong><span>{label(account.auth_type)}</span><span>{t(...accountStatus[account.status])}</span>
      {account.identity && <span>{t("GitHub login", "GitHub 用户名")} {account.identity}</span>}
      {(account.commit_name || account.commit_email) && <span>{t("Commit identity", "提交者身份")} {[account.commit_name, account.commit_email].filter(Boolean).join(" · ")}</span>}
      {account.scopes.length > 0 && <span>{account.scopes.join(", ")}</span>}
      {account.expires_at && <span>{t("Expires", "到期时间")} {time(account.expires_at)}</span>}
      <Button variant="secondary" onClick={() => edit(account)}>
        {account.auth_type === "oauth" ? t("Edit", "编辑") : t("Edit or rotate", "编辑或轮换")}
      </Button>
      {account.auth_type === "oauth" && <Button variant="secondary" disabled={!oauthEnabled} onClick={() => startLogin(account)}>{t("Reauthorize", "重新授权")}</Button>}
      <Button variant="secondary" onClick={() => actions.dialog({
        title: t(`Remove ${account.alias}`, `移除 ${account.alias}`), submit: t("Remove", "移除"), destructive: true,
        description: t("Machines explicitly using this account will switch to Guest login.", "已指定使用此账户的机器将切换到客户机登录。"),
        act: () => actions.mutate(path + "/" + segment(account.account_id), {}, { method: "DELETE", revision: account.revision }),
      })}>{t("Remove", "移除")}</Button>
    </div>)}</div>
    <label className="field"><span>{t("Account selection", "账户选择")}</span><select value={machine} onChange={event => setMachine(event.target.value)}>
      <option value="">{t("Installation default", "平台默认账户")}</option>
      {machines?.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
    </select></label>
    <Callout error={selection.error} />
    {selection.data && <div className="row">
      <span>{selection.data.effective?.account
        ? `${selection.data.effective.account.alias} · ${label(selection.data.effective.source)}`
        : selection.data.effective?.source === "guest" ? t("Guest login", "客户机登录") : label(selection.data.mode)}</span>
      <Button variant="secondary" onClick={() => changeSelection(selection.data!)}>{t("Change selection", "更改选择")}</Button>
    </div>}
  </>
}
