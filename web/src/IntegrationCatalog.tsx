import { useEffect, useState } from "react"
import { Cable, Search } from "lucide-react"
import { api } from "./api"
import { Callout } from "./common"
import { providers, useAccounts } from "./AgentAuthModal"
import type { Account, Provider } from "./AgentAuthModal"
import { PreviewBrandLogo } from "./features/catalog/PreviewBrandLogo"
import { t } from "./i18n"
import { Button } from "./ui"
import common from "./features/settings/settings.module.css"
import styles from "./subscriptions.module.css"

const toolkits = [
  { name: "Git", key: "git", category: "Source control", logo: "git", description: "Distributed version control for source code." },
  { name: "GitHub", key: "github", category: "Source control", logo: "github", description: "Repository access for your account." },
  { name: "Composio", key: "composio", category: "Apps", logo: null, description: "Add a project API key to connect apps to your machines." },
  { name: "Figma", key: "figma", category: "Design", logo: "figma", description: "Design files and collaboration." },
  { name: "Linear", key: "linear", category: "Planning", logo: "linear", description: "Project and issue tracking." },
  { name: "Neon", key: "neon", category: "Databases", logo: "neon", description: "Hosted PostgreSQL projects." },
] as const

export function IntegrationCatalog({ connect, query, setQuery, project }: {
  project?: { configured?: boolean; configure: () => void };
  connect: (toolkit: string) => void; query: string; setQuery: (value: string) => void
}) {
  const { accounts, error } = useAccounts()
  const [category, setCategory] = useState("")
  const [sort, setSort] = useState("recommended")
  const matches = (name: string, kind: string) => (!category || kind === category) && name.toLowerCase().includes(query.trim().toLowerCase())
  const shownAgents = providers.filter(agent => matches(agent.name, "Coding"))
  const shownTools = toolkits.filter(tool => (tool.key !== "composio" || project) && matches(tool.name, tool.category))
  if (sort === "name") {
    shownAgents.sort((a,b) => a.name.localeCompare(b.name))
    shownTools.sort((a,b) => a.name.localeCompare(b.name))
  }
  return <>
    <div className={common.integrationToolbar}>
      <strong>{t("Available")} <span>{shownAgents.length + shownTools.length}</span></strong>
      <label><Search size={14}/><input aria-label={t("Search integrations")} placeholder={t("Search integrations…")}
        value={query} onChange={event => setQuery(event.target.value)}/></label>
      <select aria-label={t("Category")} value={category} onChange={event => setCategory(event.target.value)}>
        <option value="">{t("All categories")}</option>{["Coding","Source control","Design","Planning","Databases",...(project ? ["Apps"] : [])].map(kind =>
          <option value={kind} key={kind}>{t(kind)}</option>)}</select>
      <select aria-label={t("Sort integrations")} value={sort} onChange={event => setSort(event.target.value)}>
        <option value="recommended">{t("Recommended")}</option><option value="name">{t("Name")}</option></select>
    </div>
    <Callout error={error}/>
    {shownAgents.length > 0 && <section className={styles.catalogSection}><h2>{t("Coding agent subscriptions")}</h2>
      <div className={styles.grid}>{shownAgents.map(provider =>
        <SubscriptionCard key={provider.id} provider={provider} account={accounts?.find(item => item.provider === provider.id)}/>)}</div>
    </section>}
    {shownTools.length > 0 && <div className={common.integrationGrid}>{shownTools.map(tool =>
      tool.key === "composio" && project ?
        <button key={tool.key} type="button" data-composio-project aria-label={t("Configure Composio")}
          disabled={project.configured === undefined} onClick={project.configure}>
          <Cable size={32}/><small>{t(project.configured === undefined ? "Loading" : project.configured ? "Configured" : "Not configured")}</small>
          <strong>{t("Configure Composio")}</strong><p>{t(project.configured ? "Your project is configured for app connections." : tool.description)}</p>
        </button> : tool.logo &&
        <button type="button" key={tool.key} onClick={() => connect(tool.key)}><PreviewBrandLogo logo={tool.logo} size={32}/>
          <small>{t(tool.category)}</small><strong>{tool.name}</strong><p>{t(tool.description)}</p></button>)}</div>}
    {!shownTools.length && !shownAgents.length && <p>{t("No matching integrations.")}</p>}
  </>
}

function SubscriptionCard({ provider, account }: {provider: Provider; account?: Account}) {
  const { open, refresh, canManage, error: loadError } = useAccounts()
  const [busy, setBusy] = useState(false)
  const [preference, setPreference] = useState(true)
  const [error, setError] = useState<unknown>()
  const [pendingAuto, setPendingAuto] = useState<boolean>()
  const auto = account?.connected ? pendingAuto ?? account.auto_sync : preference
  useEffect(() => { setPendingAuto(undefined) }, [account])
  async function toggle(next: boolean) {
    if (!account?.connected) { setPreference(next); return }
    setBusy(true); setPendingAuto(next); setError(undefined)
    try { await api.mutate("agent-accounts/" + provider.id, { auto_sync: next }, { method: "PATCH" }); refresh() }
    catch (problem) { setPendingAuto(undefined); setError(problem) } finally { setBusy(false) }
  }
  return <article className={styles.card} data-agent-provider={provider.id}>
    <div className={styles.cardTop}><PreviewBrandLogo logo={provider.logo} size={34}/><small>{t("Recommended")}</small></div>
    <h3>{provider.name}</h3><p>{t("Sign in once to sync to all your private machines.")}</p>
    <span className={styles.connected} data-connected={Boolean(account?.connected)}>{t(!account ? loadError ? "Accounts unavailable" : "Loading" : account.connected ? "Connected" : "Not connected")}{account?.account_email && " · " + account.account_email}</span>
    <div className={styles.cardBottom}><label className={styles.check}><input type="checkbox" role="switch" checked={auto}
      disabled={!account || !canManage || busy} onChange={event => void toggle(event.target.checked)}/>{t("Auto-sync")}</label>
      <div className={styles.actions}>{account?.connected ? <>
        <Button size="sm" disabled={busy || !canManage} onClick={() => open(provider, "sync")}>{t("Sync to machines")}</Button>
        <Button size="sm" disabled={busy || !canManage} onClick={() => open(provider)}>{t("Manage")}</Button>
        <Button size="sm" variant="ghost" disabled={busy || !canManage} onClick={() => open(provider, "disconnect")}>{t("Disconnect")}</Button></> :
        <Button size="sm" disabled={!account || !canManage} onClick={() => open(provider, undefined, preference)}>{t("Connect account")}</Button>}</div></div>
    <Callout error={error}/>
  </article>
}
