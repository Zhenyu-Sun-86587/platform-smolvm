import { t } from "../../i18n"
import { useCallback, useEffect, useRef, useState } from "react"
import type { Machine, Service } from "../../../../sdk/typescript/src/index"
import { service } from "../../../../sdk/typescript/src/index"
import { api, Callout, useRemote } from "../../common"
import { machineIngressPath, type MachineIngress } from "../../../../sdk/typescript/src/machine-ingress"
import { hasOpaqueID } from "../../display"
import { fixtureScene } from "../../api"
import type { Actions } from "../../main"
import { IngressControls } from "./IngressControls"
import { machineHref } from "../../routes"
import { Button } from "../../daytona/button"

function httpsOrigin(value?: string) {
  if (!value) return
  try {
    const url = new URL(value)
    if (url.protocol === "https:" && (value === url.origin || value === url.origin + "/")) return url.origin
  } catch { return undefined }
}

function usePreview(machineID: string | undefined, origin: string | undefined, ticketPath: string | undefined) {
  const [error, setError] = useState<unknown>()
  const [opening, setOpening] = useState(false)
  const request = useRef<AbortController | undefined>(undefined)
  useEffect(() => {
    setError(undefined)
    setOpening(false)
    return () => { request.current?.abort(); request.current = undefined }
  }, [origin, ticketPath])
  const open = useCallback(async (target: "_blank" | "_self") => {
    if (!machineID || !origin || !ticketPath || request.current) return
    const controller = new AbortController()
    request.current = controller
    setOpening(true)
    setError(undefined)
    try {
      await openPreview(ticketPath, origin, target, controller.signal, machineID)
    } catch (cause) {
      if (!controller.signal.aborted) setError(cause)
    } finally {
      if (request.current === controller) { request.current = undefined; setOpening(false) }
    }
  }, [machineID, origin, ticketPath])
  return { open, opening, error }
}

async function openPreview(path: string, origin: string, target: "_self" | "_blank", signal?: AbortSignal, machineID?: string) {
  const response = await api.response(path, { method: "POST", signal })
  const { action, ticket } = await response.json()
  if (signal?.aborted || (target === "_self" && location.hash.split("?")[0] !== machineHref(machineID!, "networking"))) return
  if (action !== origin + "/.sandbox/session" || typeof ticket !== "string" || !ticket.trim()) {
    throw new Error(t("The preview ticket does not match the requested HTTPS address."))
  }
  const form = document.createElement("form")
  form.method = "POST"
  form.action = action
  form.target = target
  form.rel = "noopener"
  form.hidden = true
  const input = document.createElement("input")
  input.type = "hidden"
  input.name = "ticket"
  input.value = ticket
  form.append(input)
  document.body.append(form)
  try { form.submit() } finally { form.remove() }
}

export async function openMachineDomain(machineId: string, host: string) {
  const origin = httpsOrigin("https://" + host)
  if (!origin) throw new Error(t("The domain does not identify a valid HTTPS address."))
  return openPreview(machineIngressPath(machineId) + "/preview-ticket?domain=" + encodeURIComponent(host), origin, "_blank")
}

export function PreviewButton({ item }: { item: Service }) {
  const origin = httpsOrigin(item.public_host ? "https://" + item.public_host : undefined)
  const preview = usePreview(item.machine_id, origin, item.enabled === false ? undefined : service(item.service_id) + "/preview-ticket")
  return <><Button size="sm" variant="outline" disabled={!origin || item.enabled === false || preview.opening}
    onClick={() => void preview.open("_blank")}>{preview.opening ? t("Opening…") : t("Open preview ↗")}</Button>
    <Callout error={preview.error} /></>
}

export function MachineWebAddress({ machine, services, openWeb, servicesError, actions, revision = 0 }: {
  machine: Machine; services?: Service[]; openWeb?: boolean; servicesError?: unknown; actions: Actions; revision?: number
}) {
  const path = machineIngressPath(machine.machine_id)
  const [refreshCount, setRefreshCount] = useState(0)
  const ingress = useRemote<MachineIngress>(path, revision + refreshCount)
  const origin = httpsOrigin(ingress.data?.default_https.url ?? machine.web_url)
  const [error, setError] = useState<unknown>()
  const [copied, setCopied] = useState("")
  const candidates = services?.filter(item => item.machine_id === machine.machine_id && item.enabled === true &&
    item.public_host && (item.protocol === "http" || item.protocol === "https"))
  const named = candidates?.filter(item => item.name === "web")
  const target = named?.length === 1 ? named[0] : candidates?.length === 1 ? candidates[0] : undefined
  const ready = ingress.data ? ingress.data.default_https.upstream_readiness !== "ambiguous" : Boolean(target)
  const previewPath = ingress.data ? path + "/preview-ticket" : target ? service(target.service_id) + "/preview-ticket?address=machine" : undefined
  const preview = usePreview(machine.machine_id, origin, ready ? previewPath : undefined)
  useEffect(() => {
    if (!openWeb || !origin || (!ingress.data && (!ingress.error || !services && !servicesError))) return
    const [path, query] = location.hash.split("?")
    const params = new URLSearchParams(query)
    if (path !== machineHref(machine.machine_id, "networking") || params.get("open") !== "web") return
    params.delete("open")
    history.replaceState(history.state, "", path + (params.size ? "?" + params : ""))
    if (ready) void preview.open("_self")
  }, [openWeb, origin, services, servicesError, machine.machine_id, ingress.data, ingress.error, ready, preview.open])
  const controls = ingress.data ? <IngressControls key={machine.machine_id} machineID={machine.machine_id} state={ingress.data}
    actions={actions} refresh={() => setRefreshCount(value => value + 1)}
    openDomain={host => openMachineDomain(machine.machine_id, host)} /> : !fixtureScene && <Callout error={ingress.error} />
  if (!origin) return <>{openWeb && <p className="subtle">{t("This machine has no published web address.")}</p>}{controls}</>
  return <section aria-label={t("Machine web address")}>
    <h3>{t("Machine web address")}</h3><p><span>{hasOpaqueID(origin) ? machine.name : origin}</span></p>
    <div className="actions"><Button size="sm" variant="outline" onClick={() =>
      navigator.clipboard.writeText(origin).then(() => { setCopied(origin); setError(undefined) }).catch(setError)
    }>{copied === origin ? t("Copied") : t("Copy URL")}</Button>
    {ready && <Button size="sm" variant="outline" disabled={preview.opening} onClick={() => void preview.open("_blank")}>
      {preview.opening ? t("Opening…") : t("Open machine preview ↗")}</Button>}</div>
    {!ready && <p className="subtle">{servicesError ? t("Published services could not be loaded.") : !services ? t("Checking published HTTP services…")
      : candidates?.length ? t("Name one enabled HTTP service web to select it for this address.")
      : t("Publish an HTTP or HTTPS service to preview this address.")}</p>}
    <Callout error={error || preview.error} />
    {controls}
  </section>
}
