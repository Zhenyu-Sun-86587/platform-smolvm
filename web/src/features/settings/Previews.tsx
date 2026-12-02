import { t } from "../../i18n"
import { useState } from "react"
import {
  Bot, Building2, Copy, Globe2, Link2, LockKeyhole, Plus, Search,
} from "lucide-react"
import { fixtureScene } from "../../api"
import { Button, EmptyState, Modal, PageHeader } from "../../ui"
import { CommandPreview } from "../catalog/CommandPreview"
import { DocumentationLink } from "../catalog/DocumentationLink"
import { PreviewBrandLogo } from "../catalog/PreviewBrandLogo"
import catalog from "../catalog/catalog.module.css"
import styles from "./settings.module.css"

type PreviewPage = "agents" | "integrations" | "domains" | "environment"
const pages = {
  agents: { title: "Agents", Icon: Bot, description: "How your coding agents’ turns went, across your machines, for the last 30 days. Reading them never wakes a machine." },
  integrations: { title: "Integrations", Icon: Link2, description: "Connect an account once and it’s available inside every machine. Agents and scripts can use these connections." },
  domains: { title: "Domains", Icon: Globe2, description: "Bring your own domain, point it at any of your machines." },
  environment: { title: "Environment", Icon: LockKeyhole, description: "Variables and secrets injected into your VMs’ commands." },
}
const integrations = [
  { name: "Claude Code", category: "Coding", logo: "claude", description: "Coding agent for terminal workspaces." },
  { name: "Codex", category: "Coding", logo: "codex", description: "Coding agent for your workspace." },
  { name: "Antigravity", category: "Coding", logo: "antigravity", description: "Developer tools for agent-led work." },
  { name: "Git", category: "Source control", logo: "git", description: "Distributed version control for source code." },
  { name: "GitHub", category: "Source control", logo: "github", description: "Repository access for your account." },
  { name: "GitHub App", category: "Source control", logo: "github", description: "Repository access for an organization." },
  { name: "Figma", category: "Design", logo: "figma", description: "Design files and collaboration." },
  { name: "Linear", category: "Planning", logo: "linear", description: "Project and issue tracking." },
  { name: "Neon", category: "Databases", logo: "neon", description: "Hosted PostgreSQL projects." },
] as const

export function PreviewPage({ page }: { page: PreviewPage }) {
  const [open, setOpen] = useState(false)
  const [region, setRegion] = useState("fra")
  const [agent, setAgent] = useState("claude-code")
  const { title, Icon, description } = pages[page]
  const addLabel = page === "domains" ? t("Add domain") : t("Add variable")
  if (!fixtureScene) return <>
    <PageHeader title={t(title)} icon={<Icon />} />
    <EmptyState icon={<Icon />} title={t("Unavailable on this platform")} />
    {page === "domains" && <p>{t("Manage published hostnames in")} <a href="#/networking">{t("Services")}</a>.</p>}
  </>
  return <>
    <PageHeader title={t(title)} icon={<Icon />} description={t(description)} className={page === "integrations" ? catalog.stackedHeading : undefined}
      actions={page !== "agents" && <><DocumentationLink />
        {(page === "domains" || page === "environment") && <Button variant="primary" onClick={() => setOpen(true)}><Plus size={15} /> {addLabel}</Button>}</>} />
    {page === "integrations" ? <IntegrationGrid /> : page === "agents" ? <>
      <div className={catalog.toolbar}><select className={catalog.scope} aria-label={t("Machine scope")}><option>{t("All machines")}</option><option>atlas-dev</option></select></div>
      <section className={catalog.featurePanel} data-split="true">
        <div><h2>{t("No agent runs yet")}</h2><p>{t("Finished coding agent turns appear here when agent sessions are available.")}</p></div>
        <div><span className={styles.eyebrow}>{t("Agent sessions")}</span><pre>{t("Start a session\n\nMachine    atlas-dev\nAgent      Coding assistant\nStatus     Idle")}</pre></div>
      </section>
    </> : page === "domains" ? <>
      <p className={styles.wildcard}>{t("An organization-wide wildcard domain can cover all machines in a region.")} <a href="#/settings">{t("View settings")}</a></p>
      <div className={catalog.toolbar}><div className={catalog.actions}><select className={catalog.regionSelect} aria-label={t("Region")} value={region} onChange={event => setRegion(event.target.value)}>
        <option value="fra">{t("Frankfurt")}</option><option value="nyc">{t("New York")}</option>
      </select></div></div>
      <p className={catalog.empty}>{t("No domains in this region.")}</p>
    </> : <section className={catalog.featurePanel} data-split="true">
      <div><h2>{t("Add a variable or secret")}</h2><p>{t("Workspace variables and secrets appear here when this capability is available.")}</p>
        <Button variant="primary" onClick={() => setOpen(true)}>{t("Add variable")}</Button></div>
      <div><span className={styles.eyebrow}>{t("Example")}</span><pre>{`DATABASE_URL=postgres://…\nAPI_TOKEN=••••••••`}</pre></div>
    </section>}
    {open && <Modal open onOpenChange={value => { if (!value) setOpen(false) }} title={addLabel} className={catalog.smallModal}
      description={page === "domains" ? t("Custom domain setup is available as a preview.") : t("Workspace environment settings are available as a preview.")}
      footer={<Button onClick={() => setOpen(false)}>{t("Close")}</Button>}>
      <div className={catalog.form}>{page === "domains" ? <label>{t("Hostname")}<input placeholder="app.example.test" /></label> : <>
        <label>{t("Name")}<input placeholder="APP_REGION" /></label><label>{t("Value")}<input placeholder="local" /></label></>}</div>
    </Modal>}
  </>
}

function IntegrationGrid() {
  const [query, setQuery] = useState("")
  const [category, setCategory] = useState("")
  const [sort, setSort] = useState("recommended")
  const [detail, setDetail] = useState<typeof integrations[number]>()
  const shown = integrations.filter(item => (!category || item.category === category) && item.name.toLowerCase().includes(query.trim().toLowerCase()))
  if (sort === "name") shown.sort((first, second) => first.name.localeCompare(second.name))
  return <>
    <div className={styles.integrationToolbar}>
      <strong>{t("Available")} <span>{shown.length}</span></strong>
      <label><Search size={14} /><input aria-label={t("Search integrations")} placeholder={t("Search integrations…")} value={query} onChange={event => setQuery(event.target.value)} /></label>
      <select aria-label={t("Category")} value={category} onChange={event => setCategory(event.target.value)}>
        <option value="">{t("All categories")}</option>{Array.from(new Set(integrations.map(item => item.category))).map(item => <option key={item} value={item}>{t(item)}</option>)}
      </select>
      <select aria-label={t("Sort integrations")} value={sort} onChange={event => setSort(event.target.value)}><option value="recommended">{t("Recommended")}</option><option value="name">{t("Name")}</option></select>
    </div>
    <div className={styles.integrationGrid}>
      {shown.map(item => <button type="button" key={item.name} onClick={() => setDetail(item)}>
        <PreviewBrandLogo logo={item.logo} size={36} /><small>{t("Recommended")}</small>
        <strong>{item.name}</strong><p>{t(item.description)}</p>
      </button>)}
    </div>
    {!shown.length && <p className={catalog.empty}>{t("No matching integrations.")}</p>}
    {detail && <Modal open onOpenChange={value => { if (!value) setDetail(undefined) }} title={detail.name}
      description={t(detail.description)} footer={<Button onClick={() => setDetail(undefined)}>{t("Close")}</Button>}>
      <p>{t("Connections are unavailable in preview.")}</p>
    </Modal>}
  </>
}

const sections = [["", "General"], ["members", "Members"], ["teams", "Teams"], ["billing", "Billing"], ["usage", "Usage"]]
export function OrganizationPreview({ tab }: { tab?: string }) {
  const [create, setCreate] = useState(false)
  const [edit, setEdit] = useState(false)
  const [copied, setCopied] = useState("")
  const orgID = "org_example-workspace"
  async function copyID() {
    try {
      await navigator.clipboard.writeText(orgID)
      setCopied(t("Copied"))
    } catch {
      setCopied(t("Copy unavailable"))
    }
  }
  return <>
    <PageHeader title={t("Organization settings")} icon={<Building2 />} description={t("Identity, members, billing, and settings for your organization.")} actions={<DocumentationLink />} />
    <nav className={styles.tabs} aria-label={t("Settings sections")}>{sections.map(([id, title]) => <a key={title} href={"#/settings" + (id ? "/" + id : "")}
      aria-current={(tab ?? "") === id ? "page" : undefined}>{t(title)}</a>)}</nav>
    {tab === "teams" ? <>
      <div className={styles.sectionToolbar}><span className={styles.eyebrow}>{t("0 teams")}</span><Button className={catalog.neutralPrimary} variant="primary" onClick={() => setCreate(true)}>{t("Create team")}</Button></div>
      <section className={catalog.featurePanel}><div><h2>{t("No teams yet")}</h2><p>{t("Create a team to group organization members.")}</p></div></section>
    </> : !tab ? <>
      <section className={styles.previewSection}>
        <h2>{t("Identity")}</h2><p>{t("Find the organization name and ID for API and CLI calls.")}</p>
        <div className={styles.identityCard}>
          <button className={styles.editName} type="button" onClick={() => setEdit(true)}>{t("Edit")}</button>
          <span className={styles.eyebrow}>{t("Organization name")}</span><strong>{t("Example Workspace")}</strong>
          <span className={styles.eyebrow}>{t("Organization ID")}</span>
          <div className={styles.identityId}><code>{orgID}</code><button type="button" aria-label={t("Copy organization ID")} onClick={copyID}><Copy size={13} /></button>
            {copied && <span role="status">{copied}</span>}</div>
        </div>
      </section>
      <section className={styles.previewSection}><h2>{t("Wildcard domain")}</h2><p>{t("A wildcard domain covers the machines in a region. Each region can have its own, such as preview.example.test for Frankfurt.")}</p>
        <div className={styles.wildcardRows}><span><small>FRA</small> {t("No wildcard domain")}</span><span><small>NYC</small> {t("No wildcard domain")}</span></div></section>
    </> : <EmptyState title={t(`${sections.find(([id]) => id === tab)?.[1] ?? "Settings"} preview`, `${sections.find(([id]) => id === tab)?.[1] ?? "Settings"}预览`)} />}
    {edit && <Modal open onOpenChange={value => { if (!value) setEdit(false) }} title={t("Edit organization name")}
      description={t("Organization identity is available as a preview.")} footer={<Button onClick={() => setEdit(false)}>{t("Close")}</Button>}>
      <div className={catalog.form}><label>{t("Organization name")}<input defaultValue="Example Workspace" /></label></div>
    </Modal>}
    {create && <Modal open onOpenChange={value => { if (!value) setCreate(false) }} title={t("Create team")}
      description={t("Team management is available as a preview.")} footer={<Button onClick={() => setCreate(false)}>{t("Close")}</Button>}>
      <div className={catalog.form}><label>{t("Team name")}<input placeholder={t("Engineering")} /></label></div>
    </Modal>}
  </>
}
