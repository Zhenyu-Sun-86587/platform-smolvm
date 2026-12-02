import { useSyncExternalStore } from "react"

const key = "sandbox.advancedMode"
const event = "sandbox-advanced-mode-change"
let fallback = false

function read() {
  try { return localStorage.getItem(key) === "true" } catch { return fallback }
}

function subscribe(update: () => void) {
  const storage = (change: StorageEvent) => { if (change.key === key || change.key === null) update() }
  window.addEventListener("storage", storage)
  window.addEventListener(event, update)
  return () => {
    window.removeEventListener("storage", storage)
    window.removeEventListener(event, update)
  }
}

export function setAdvancedMode(enabled: boolean) {
  fallback = enabled
  try { localStorage.setItem(key, String(enabled)) } catch {}
  window.dispatchEvent(new Event(event))
}

export const useAdvancedMode = () => useSyncExternalStore(subscribe, read)
export const isAdvancedPage = (page: string) => ["templates", "operations", "diagnostics"].includes(page)
