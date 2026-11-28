import type RFB from "@novnc/novnc"
import type { DesktopSession } from "../../../../sdk/typescript/src/index"
import { ComputerResource } from "../../../../sdk/typescript/src/computer"
import { api, segment } from "../../api"

export type ViewerSession = DesktopSession & { end_reason?: string }
export const computer = new ComputerResource(api)

export function releaseViewerOnExit(id: string, epoch: string) {
  return api.response("desktop-sessions/" + segment(id), {
    method: "DELETE", keepalive: true, body: "{}",
    headers: { "Content-Type": "application/json", "If-Control-Epoch": epoch, "Idempotency-Key": crypto.randomUUID() },
  }).then(response => response.body?.cancel()).catch(() => {})
}

/** noVNC handles window blur. Release its tracked keys when focus moves to controls in this tab, too. */
export function bindViewerKeys(surface: HTMLElement, viewer: RFB, launch?: () => void) {
  const down = new Map<string, KeyboardEvent>()
  function keydown(event: KeyboardEvent) {
    if (launch && (event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "b") {
      event.preventDefault()
      event.stopPropagation()
      release()
      launch()
      return
    }
    if (event.target instanceof HTMLCanvasElement && event.code) down.set(event.code, event)
  }
  function keyup(event: KeyboardEvent) {
    down.delete(event.code)
  }
  function release() {
    for (const event of down.values()) {
      event.target?.dispatchEvent(new KeyboardEvent("keyup", {
        key: event.key, code: event.code, location: event.location, bubbles: true, cancelable: true,
      }))
    }
    down.clear()
  }
  function paste(event: ClipboardEvent) {
    if (!event.clipboardData?.types.includes("text/plain")) return
    event.preventDefault()
    viewer.clipboardPasteFrom(event.clipboardData.getData("text/plain"))
  }
  function preventMenu(event: MouseEvent) { event.preventDefault() }

  surface.addEventListener("keydown", keydown, true)
  surface.addEventListener("keyup", keyup, true)
  surface.addEventListener("focusout", release)
  surface.addEventListener("paste", paste)
  surface.addEventListener("contextmenu", preventMenu)
  window.addEventListener("blur", release)
  return () => {
    release()
    surface.removeEventListener("keydown", keydown, true)
    surface.removeEventListener("keyup", keyup, true)
    surface.removeEventListener("focusout", release)
    surface.removeEventListener("paste", paste)
    surface.removeEventListener("contextmenu", preventMenu)
    window.removeEventListener("blur", release)
  }
}
