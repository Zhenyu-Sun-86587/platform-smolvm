export const pages = [
  "dashboard", "machines", "snapshots", "volumes", "tasks", "networking",
  "api-keys", "settings", "operations", "diagnostics", "templates", "backups",
  "agents", "integrations", "domains", "environment", "automations",
] as const

export type Page = typeof pages[number]
export type Route =
  | { page: Page; id?: string; action?: "new" }
  | { page: "machine"; id: string; tab: string; detailId?: string; openWeb?: boolean; savedFiles?: boolean }
  | { page: "desktop"; id: string }
  | { page: "terminal"; id: string; execId?: string }
  | { page: "authorize-device"; id: string; code: string }

export const pageHref = (page: Page, id?: string) => "#/" + page + (id ? "/" + encodeURIComponent(id) : "")
export const machineHref = (id: string, tab?: string, detailId?: string) =>
  pageHref("machines", id) + (tab ? "/" + encodeURIComponent(tab) + (detailId ? "/" + encodeURIComponent(detailId) : "") : "")
export const terminalHref = (id: string, execId?: string) =>
  "#/terminal/" + encodeURIComponent(id) + (execId ? "/" + encodeURIComponent(execId) : "")
export const desktopHref = (id: string) => "#/desktop/" + encodeURIComponent(id)

export function readRoute(hash: string): Route {
  const [path, query] = hash.replace(/^#\/?/, "").split("?")
  const [head, rawId, rawTab, rawDetailId] = path.split("/")
  const params = new URLSearchParams(query)
  try {
    const id = rawId ? decodeURIComponent(rawId) : undefined
    const tab = rawTab ? decodeURIComponent(rawTab) : undefined
    if (head === "machines" && id) return {
      page: "machine", id, tab: tab ?? "overview",
      detailId: rawDetailId ? decodeURIComponent(rawDetailId) : undefined,
      openWeb: tab === "networking" && params.get("open") === "web",
      savedFiles: tab === "files" && params.get("view") === "saved",
    }
    if (head === "terminal" && id) return { page: "terminal", id, execId: tab }
    if (head === "desktop" && id) return { page: "desktop", id }
    if (head === "authorize-device" && id) {
      const code = params.get("code")
      if (code) return { page: "authorize-device", id, code }
    }
    const action = params.get("action") === "new" ? "new" : undefined
    const page = pages.find(page => page === head)
    if (page) return { page, id, action }
  } catch {
    return { page: "machines" }
  }
  return { page: head ? "machines" : "dashboard" }
}
