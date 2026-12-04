import { isAdvancedPage, useAdvancedMode } from "./advanced-mode"
import { LanguageSwitcher, t, useI18n } from "./i18n"
import * as Dialog from "@radix-ui/react-dialog"
import { Fragment, useEffect, useRef, useState } from "react"
import type { ReactNode } from "react"
import {
  Activity, Bot, Box, ChevronRight, ChevronUp, ChevronsLeft, Code2, Globe2, HardDrive, Home,
  Languages, KeyRound, Layers3, Link2, ListChecks, LockKeyhole, LogOut, Menu, Moon, PanelsTopLeft, Workflow,
  Building2, Check, Plus, Search, Server, Settings2, Smartphone, Sun, X,
} from "lucide-react"
import type { Machine, Snapshot, Organization } from "../../sdk/typescript/src/index"
import { friendlyText } from "./display"
import { fixtureScene, useCollection } from "./api"
import { CommandPalette } from "./features/shell/CommandPalette"
import type { CommandGroup } from "./features/shell/CommandPalette"
import { machineHref } from "./routes"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "./daytona/dropdown-menu"
import { guardCoveredDialogEscape, IconButton, Modal, useMobile } from "./ui"

const core = [
  { page: "dashboard", name: "Dashboard", icon: Home },
  { page: "machines", name: "Machines", icon: Server, keywords: "vm workspaces environments" },
  { page: "snapshots", name: "Snapshots", icon: Layers3, keywords: "capture restore" },
  { page: "volumes", name: "Volumes", icon: HardDrive, keywords: "volume disks storage" },

  { page: "automations", name: "Automations", icon: Workflow, keywords: "schedule events jobs" },
  { page: "agents", name: "Agents", icon: Bot },
]
const workspace = [
  { page: "tasks", name: "Tasks", icon: ListChecks, keywords: "persistent tasks commands output" },
  { page: "networking", name: "Networking", icon: Globe2, keywords: "services domains ports", liveOnly: true },
  { page: "integrations", name: "Integrations", icon: Link2 },
  { page: "environment", name: "Environment vars", icon: LockKeyhole },
  { page: "api-keys", name: "API keys", icon: KeyRound, keywords: "tokens credentials" },
  { page: "domains", name: "Domains", icon: Globe2, keywords: "DNS HTTPS certificates" },
]
const platform = [
  { page: "templates", name: "Templates", icon: PanelsTopLeft, keywords: "images warm pool", liveOnly: true },
  { page: "backups", name: "Backups", icon: HardDrive, keywords: "backup policies disaster recovery", liveOnly: true },
  { page: "operations", name: "Operations", icon: Activity, keywords: "operation progress", liveOnly: true },
  { page: "diagnostics", name: "Diagnostics", icon: Activity },
  { page: "settings", name: "Settings", icon: Settings2 },
]
type NavigationItem = (typeof core | typeof workspace | typeof platform)[number]
const groups = [
  { label: "Core", items: core },
  { label: "Workspace", items: workspace },
  { label: "Platform", items: platform },
]
const all = [...core, ...workspace, ...platform]
const inSidebar = (item: NavigationItem) => !(fixtureScene && "liveOnly" in item && item.liveOnly)
const itemName = (item: NavigationItem) => t(item.name)
const secondaryPages = new Set(["tasks", "networking", "backups"])
const searchOnly = new Set(["networking", "templates", "backups"])
const initiallyOpen = ["14", "20", "35"].includes(fixtureScene ?? "")

function stored(key: string) {
  try { return localStorage.getItem(key) } catch { return undefined }
}
function save(key: string, value: string) {
  try { localStorage.setItem(key, value) } catch {}
}

export function Brand({ collapsed = false }: { collapsed?: boolean }) {
  return <a className="brand" href="#/dashboard" aria-label={t("Sandbox dashboard")}>
    <span className="brand-mark"><Box size={18} strokeWidth={1.75} /></span>
    {!collapsed && <span>Sandbox</span>}
  </a>
}
export function SourceLinks() {
  return <div className="source-links">
    <Code2 size={14} aria-hidden="true" /><a href="/assets/console-source.tar.gz" download>{t("Source")}</a>
    <span aria-hidden="true">·</span><a href="/assets/console-notices.txt" target="_blank" rel="noreferrer">{t("Licenses")}</a>
  </div>
}

function allowsShortcuts(target: EventTarget | null) {
  return !(target instanceof Element && target.closest(
    "input, textarea, select, [contenteditable]:not([contenteditable=false]), .xterm, [data-app-shortcuts=off]",
  ))
}

export function Shell({ page, machines, runtime, ready, username, organizations, organization, selectOrganization, signOut, revision, children }: {
  page: string
  machines?: Machine[]
  runtime?: string
  ready?: boolean
  username?: string
  organizations?: Organization[]
  organization?: Organization
  selectOrganization: (id: string) => void
  signOut: () => void
  revision: number
  children: (commands: { onSearch: () => void }) => ReactNode
}) {
  const { lang, setLanguage } = useI18n()
  const advanced = useAdvancedMode()
  const visible = (item: NavigationItem) => advanced || !isAdvancedPage(item.page)
  const mobile = useMobile()
  const [menuOpen, setMenuOpen] = useState(fixtureScene === "42")
  const [phoneOpen, setPhoneOpen] = useState(false)
  const [collapsed, setCollapsed] = useState(() => !fixtureScene && stored("sandbox.navigation") === "collapsed")
  const [searchOpen, setSearchOpen] = useState(initiallyOpen)
  const [fixturePalette, setFixturePalette] = useState(initiallyOpen)
  const [dark, setDark] = useState(() => document.documentElement.classList.contains("dark"))
  const navigationTrigger = useRef<HTMLButtonElement>(null)
  const navigationDialog = useRef<HTMLDivElement>(null)
  const finder = useRef<HTMLButtonElement>(null)
  const commandTrigger = useRef<HTMLElement | null>(null)
  const snapshots = useCollection<Snapshot>(searchOpen ? "snapshots" : "", revision)
  const selected = all.find(item => item.page === page)
  const title = selected ? itemName(selected) : t("Workspace")
  const navActive = page
  const apple = /Mac|iPhone|iPad/.test(navigator.platform)
  const shortcut = apple ? "⌘ B" : "Ctrl B"

  const openSearch = () => {
    commandTrigger.current = document.activeElement as HTMLElement | null
    setFixturePalette(false)
    setSearchOpen(true)
  }
  const restoreSearchFocus = () => {
    const target = commandTrigger.current
    if (target?.isConnected && target !== document.body) {
      target.focus({ preventScroll: true })
    } else {
      (mobile ? navigationTrigger.current : finder.current)?.focus({ preventScroll: true })
    }
  }
  useEffect(() => {
    const key = (event: globalThis.KeyboardEvent) => {
      if (event.defaultPrevented || event.isComposing || event.repeat || event.altKey ||
        !(event.metaKey || event.ctrlKey) || !["b", "k"].includes(event.key.toLowerCase())) return
      if (!searchOpen && !allowsShortcuts(event.target)) return
      event.preventDefault()
      if (searchOpen) setSearchOpen(false)
      else openSearch()
    }
    const close = () => { setMenuOpen(false); setSearchOpen(false); setPhoneOpen(false) }
    addEventListener("keydown", key)
    addEventListener("hashchange", close)
    return () => {
      removeEventListener("keydown", key)
      removeEventListener("hashchange", close)
    }
  }, [searchOpen])

  const toggleTheme = () => {
    document.documentElement.classList.toggle("dark", !dark)
    save("sandbox.theme", dark ? "light" : "dark")
    setDark(!dark)
  }
  const pageCommands = all.filter(visible).map(item => ({
    id: item.page, name: itemName(item), href: "#/" + item.page,
    keywords: [item.name, "keywords" in item ? item.keywords : ""].join(" "),
    icon: <item.icon size={16} aria-hidden="true" />,
  }))
  const commands: CommandGroup[] = [
    { name: t("Jump to"), commands: pageCommands.filter(command => !fixtureScene || !searchOnly.has(command.id)) },
    { name: t("Create"), commands: [{ id: "new-machine", name: t("New machine"), href: "#/machines?action=new", icon: <Plus size={16} /> },
      { id: "new-key", name: t("New API key"), href: "#/api-keys?action=new", icon: <Plus size={16} /> },
      ...(fixtureScene ? [{ id: "new-variable", name: t("New variable or secret"), href: "#/environment", icon: <Plus size={16} /> }] : [])] },
    { name: t("Platform"), searchOnly: true, commands: fixtureScene ? pageCommands.filter(command => searchOnly.has(command.id)) : [] },
    { name: t("Machines"), searchOnly: true, commands: (machines ?? []).map(machine => ({
      id: "machine-" + machine.machine_id, name: machine.name, href: machineHref(machine.machine_id),
      keywords: machine.machine_id, icon: <Box size={16} aria-hidden="true" />,
    })) },
    { name: t("Saved states"), searchOnly: true, commands: (snapshots.items ?? []).map((snapshot, index) => ({
      id: "snapshot-" + snapshot.snapshot_id, name: friendlyText(snapshot.label) || t(`Snapshot ${index + 1}`, `快照 ${index + 1}`),
      href: snapshot.source_machine_id ? machineHref(snapshot.source_machine_id, "checkpoints") : "#/snapshots",
      keywords: snapshot.snapshot_id, icon: <Layers3 size={16} aria-hidden="true" />,
    })) },
  ]

  const navigation = (compact: boolean, drawer: boolean) => <>
    <div className="brand-line">
      <Brand collapsed={compact} />
      {drawer
        ? <Dialog.Close asChild><IconButton aria-label={t("Close navigation")}><X size={17} /></IconButton></Dialog.Close>
        : <IconButton className="navigation-collapse" aria-label={compact ? t("Expand sidebar") : t("Collapse sidebar")}
          onClick={() => { setCollapsed(!collapsed); save("sandbox.navigation", collapsed ? "expanded" : "collapsed") }}>
          {compact ? <ChevronRight size={15} /> : <ChevronsLeft size={16} />}
        </IconButton>}
    </div>
    <button className="finder" onClick={openSearch} aria-label={t("Open command palette")} ref={drawer ? undefined : finder} title={shortcut}>
      <Search size={15} aria-hidden="true" />{!compact && <><span>{t("Search…")}</span>{!drawer && <kbd>{shortcut}</kbd>}</>}
    </button>
    <div className="shell-links">
      {groups.map(({ label, items }) => <nav aria-label={t(label)} key={label}>
        {items.filter(item => visible(item) && (advanced || !secondaryPages.has(item.page) || navActive === item.page) && (inSidebar(item) || isAdvancedPage(item.page))).map(item => <Fragment key={item.page}>
          <a href={"#/" + item.page} aria-current={navActive === item.page ? "page" : undefined}
            aria-label={compact ? itemName(item) : undefined} title={compact ? itemName(item) : undefined}
            onClick={drawer ? () => setMenuOpen(false) : undefined}>
            <item.icon size={20} aria-hidden="true" />{!compact && itemName(item)}
          </a>
          {drawer && fixtureScene && item.page === "machines" &&
            <button className="sidebar-phone" onClick={() => { setMenuOpen(false); setPhoneOpen(true) }}>
              <Smartphone size={20} aria-hidden="true" />{t("Connect from phone")} </button>}
        </Fragment>)}
      </nav>)}
    </div>
    <footer className="sidebar-footer">
      <DropdownMenu modal={false}>
        <DropdownMenuTrigger asChild>
          <button className="account" aria-label={t("Workspace account")}>
            <span className="avatar" aria-hidden="true">{username?.[0]?.toUpperCase() ?? "S"}</span>
            {!compact && <><span className="account-copy">{username ?? t("Local account")}
              <small>{fixtureScene ? t("Sandbox workspace") : organization?.name ?? t("Self-hosted workspace")}</small>
            </span><ChevronUp size={13} aria-hidden="true" /></>}
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent className="account-menu" side="top" align="start">
          {organizations?.map(item => <DropdownMenuItem key={item.organization_id} onSelect={() => {
            if (item.organization_id !== organization?.organization_id) selectOrganization(item.organization_id)
          }}>{item.organization_id === organization?.organization_id ? <Check /> : <Building2 />}{item.name}</DropdownMenuItem>)}
          <DropdownMenuItem onSelect={() => setLanguage(lang === "en" ? "zh" : "en")}><Languages />中 / EN</DropdownMenuItem>
          <DropdownMenuItem onSelect={toggleTheme}>{dark ? <Sun /> : <Moon />}{dark ? t("Use light theme") : t("Use dark theme")}</DropdownMenuItem>
          <DropdownMenuItem asChild><a href="/assets/console-source.tar.gz" download><Code2 />{t("Source")}</a></DropdownMenuItem>
          <DropdownMenuItem asChild><a href="/assets/console-notices.txt" target="_blank" rel="noreferrer"><Code2 />{t("Licenses")}</a></DropdownMenuItem>
          <DropdownMenuItem onSelect={signOut}><LogOut />{t("Sign out")}</DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </footer>
  </>

  return <div className="shell" data-sidebar-collapsed={collapsed ? "" : undefined}>
    {!mobile && <aside className="sidebar" aria-label={t("Sidebar")}>{navigation(collapsed, false)}</aside>}
    <div className="main-column">
      <header className="topbar">
        {mobile
          ? <IconButton ref={navigationTrigger} aria-label={t("Open navigation")} aria-expanded={menuOpen} onClick={() => setMenuOpen(true)}><Menu size={19} /></IconButton>
          : <><a className="workspace-crumb" href="#/dashboard">{organization?.name ?? t("Sandbox workspace")}</a><span className="crumb-separator" aria-hidden="true">/</span></>}
        <span className="topbar-page">{title}</span>
        <div className="top-tools">
          <LanguageSwitcher />
          <IconButton aria-label={dark ? t("Use light theme") : t("Use dark theme")} onClick={toggleTheme}>
            {dark ? <Sun size={17} /> : <Moon size={17} />}
          </IconButton>
          {advanced && <a href="#/diagnostics" className="runtime" aria-label={t("Runtime diagnostics")}
            title={(runtime ? "smolvm " + friendlyText(runtime) + " · " : "") + (ready ? t("Runtime ready") : t("Awaiting runtime readiness", "等待运行时就绪"))}>
            <Box size={17} aria-hidden="true" /><span data-ready={Boolean(ready)} aria-hidden="true" />
          </a>}
        </div>
      </header>
      <main className="workspace" id="workspace">{children({ onSearch: openSearch })}</main>
    </div>
    {mobile && <Dialog.Root open={menuOpen} onOpenChange={setMenuOpen}>
      <Dialog.Portal>
        <Dialog.Overlay className="console-overlay navigation-overlay" />
        <Dialog.Content className="sidebar sidebar-drawer" aria-describedby={undefined} ref={navigationDialog}
          onOpenAutoFocus={event => { event.preventDefault(); navigationDialog.current?.focus({ preventScroll: true }) }}
          onEscapeKeyDown={event => guardCoveredDialogEscape(event, navigationDialog.current)}
          onCloseAutoFocus={event => { event.preventDefault(); navigationTrigger.current?.focus({ preventScroll: true }) }}>
          <Dialog.Title className="sr-only">{t("Workspace navigation")}</Dialog.Title>
          {navigation(false, true)}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>}
    <Modal open={phoneOpen} onOpenChange={setPhoneOpen} title={t("Connect from phone")}>
      <p>{t("Open a machine’s connection options for the SSH commands you can use in a mobile SSH client.")}</p>
      <a href="#/machines" onClick={() => setPhoneOpen(false)}>{t("View machines")}</a>
    </Modal>
    {searchOpen && <CommandPalette groups={commands} account={username} onClose={() => setSearchOpen(false)}
      restoreFocus={restoreSearchFocus} initialQuery={fixturePalette && fixtureScene === "20" ? "snapshot" : ""}
      initialIndex={fixturePalette && fixtureScene === "35" ? 1 : 0} />}
  </div>
}
