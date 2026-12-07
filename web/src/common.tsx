import { locale, t } from "./i18n"
import { ReactNode, useEffect, useRef, useState } from "react"
import { PlatformError } from "../../sdk/typescript/src/index"
import type { Machine, NetworkMode } from "../../sdk/typescript/src/index"

import { api, segment } from "./api"
import { friendlyText, hasOpaqueID } from "./display"
import { Dialog as Root, DialogContent, DialogTitle, DialogDescription, DialogHeader, DialogFooter, DialogOverlay } from "./daytona/dialog"
import { Button } from "./daytona/button"
import { AlertCircle } from "lucide-react"
export { api, segment } from "./api"
export const query = (value: string) => new URLSearchParams({ path: value }).toString()
export const label = (value: string) => value === "unknown" ? t("Unverified", "待确认")
  : t(friendlyText(value).replace(/_/g, " ").replace(/^./, char => char.toUpperCase()))
export const isAuthError = (error: unknown) => error instanceof PlatformError && error.status === 401
export const networkModes: { value: NetworkMode; label: string }[] = [
  { value: "native", label: "Native IP" },
  { value: "fixed_internal", label: "Fixed internal IP" },
]

export const bundleBound = (m: Machine) => Boolean(m.binding?.runtime_bundle_id || m.binding?.runtime_instance_id)
export function machinePowerState(m: Machine) {
  if (m.power_state) return m.power_state
  if (bundleBound(m)) return "unknown"
  if (m.observed_state === "paused") return "hibernated"
  if (m.observed_state === "created") return "stopped"
  return m.observed_state
}

export type MachinePressureNotice = {
  tone: "bad" | "pending"
  badge: string
  detail: string
  action: "start" | "wake"
}

function readReasonText(raw: unknown): string {
  if (typeof raw === "string") return raw.trim()
  if (raw && typeof raw === "object") {
    const record = raw as Record<string, unknown>
    for (const key of ["reason", "stop_reason", "state_reason", "message", "code"]) {
      if (typeof record[key] === "string" && record[key].trim()) return record[key].trim()
    }
  }
  return ""
}

export function machinePressureNotice(m: Machine): MachinePressureNotice | undefined {
  const reason = readReasonText(m.binding?.state_reason) || readReasonText(m.state_reason)
  if (!reason) return undefined
  if (reason === "oom_pressure_evicted" || reason.includes("oom_pressure_evicted")) {
    return {
      tone: "bad",
      badge: t("OOM pressure evicted"),
      detail: t("Stopped under critical host memory pressure to protect the Worker node."),
      action: "start",
    }
  }
  if (reason === "pressurePaused" || reason.startsWith("host memory pressure:") || reason.startsWith("VM memory slice pressure:")) {
    return {
      tone: "pending",
      badge: t("Pressure hibernated"),
      detail: reason === "pressurePaused" ? t("Paused automatically under host memory pressure.") : reason,
      action: machinePowerState(m) === "stopped" ? "start" : "wake",
    }
  }
  return undefined
}

export function fullStateBlock(m: Machine, key: string) {
  const capability = m.capabilities?.[key]
  if (capability?.status === "supported" && capability.supported) return undefined
  return friendlyText(capability?.message ?? capability?.reason_code) || t("Capability has not been verified for this machine.")
}

export function useRemote<T>(path: string, revision: number) {
  const [data, setData] = useState<T>()
  const [error, setError] = useState<unknown>()
  const [loadedPath, setLoadedPath] = useState<string>()
  useEffect(() => {
    if (!path) return
    const abort = new AbortController()
    api.get<T>(path, abort.signal).then(data => {
      if (abort.signal.aborted) return
      setData(data)
      setError(undefined)
      setLoadedPath(path)
    }).catch(error => {
      if (abort.signal.aborted) return
      setData(undefined)
      setError(error)
      setLoadedPath(path)
    })
    return () => abort.abort()
  }, [path, revision])
  return { data: loadedPath === path ? data : undefined, error: loadedPath === path ? error : undefined }
}

export function Callout({ error, onFollowOperation }: { error: unknown; onFollowOperation?: () => void }) {
  if (!error) return null
  const message = error instanceof Error ? error.message : String(error)
  const detail = error instanceof PlatformError ? error.detail : undefined
  return <div className="callout" role="alert">
    <AlertCircle size={16} /><strong>{detail?.code ? label(detail.code.toLowerCase()) : t("Request failed")}</strong><span>{friendlyText(t(message))}</span>
    {detail?.capability && detail.reason_code && <span>{friendlyText(label(detail.reason_code))}</span>}
    {!!detail?.candidates?.length && <ul>{detail.candidates.map(candidate =>
      <li key={candidate.worker_id + "/" + (candidate.runtime_instance_id ?? "")}>
        {hasOpaqueID(candidate.worker_id) ? t("Worker", "工作节点") : candidate.worker_id} · {friendlyText(label(candidate.reason))}
      </li>)}</ul>}
    {detail?.stage && <span>{t("Stage")} {label(detail.stage)}</span>}
    {detail?.scope && <span>{t("Scope")} {label(detail.scope)}</span>}
    {detail?.operation_id && <a href={"#/operations/" + segment(detail.operation_id)} onClick={onFollowOperation}>{t("View original operation")}</a>}
    {detail?.effect && <span>{t("Effect")} {label(detail.effect)}</span>}
    {detail?.retry && <span>{t("Retry")} {label(detail.retry)}</span>}
  </div>
}

export function State({ value }: { value?: string | null }) {
  if (!value) return <span className="muted">—</span>
  const tone = ["running", "ready", "healthy", "succeeded", "active", "enabled"].includes(value) ? "good"
    : ["failed", "recovery_required", "degraded", "unreachable", "interrupted"].includes(value) ? "bad"
      : ["queued", "observing", "dispatching", "suspect", "not_ready", "cancelling", "verification_pending", "partial", "stale"].includes(value) ? "pending"
        : value === "standby" || value === "starting" ? "info" : "neutral"
  return <span className={`state ${tone}`} data-state-value={value}><i aria-hidden="true" />{value === "paused" ? t("Hibernated") : label(value)}</span>
}

export function Section({ title, actions, children }: { title: string; actions?: ReactNode; children: ReactNode }) {
  return <section className="panel section">
    <header className="panel-head"><h2>{title}</h2>{actions && <div className="actions">{actions}</div>}</header>
    <div className="section-body">{children}</div>
  </section>
}

export function CopyValue({ value, caption }: { value: string; caption: string }) {
  const [result, setResult] = useState("")
  useEffect(() => setResult(""), [value])
  return <button type="button" className="text-button" onClick={async () => {
    try {
      await navigator.clipboard.writeText(value)
      setResult(t("Copied", "已复制"))
    } catch {
      setResult(t("Copy unavailable", "无法复制"))
    }
  }}>{result || caption}</button>
}

const enumFields = new Set([
  "state", "status", "power", "power_state", "desired_power", "last_confirmed_power",
  "availability", "guest_management", "workload", "network_identity", "services", "mode",
  "boot_mode", "default_boot_mode", "effective_status", "source", "verification", "security",
])

function detailValue(key: string, value: unknown): ReactNode {
  if (value == null || value === "") return "—"
  if (typeof value === "boolean") return value ? t("Yes") : t("No")
  if (typeof value !== "object") {
    if (typeof value === "string" && (hasOpaqueID(value) || /^ssh-\S+ \S+/.test(value))) {
      return <CopyValue value={value} caption={t("Copy value", "复制值")} />
    }
    if (typeof value === "string" && enumFields.has(key)) {
      return value === "oci" ? "OCI" : label(value)
    }
    return String(value)
  }
  if (Array.isArray(value)) {
    if (!value.length) return "—"
    return <ul className="detail-items">{value.map((item, index) => <li key={index}>{detailValue(key, item)}</li>)}</ul>
  }
  const fields = detailFields(value)
  if (!fields.length) return "—"
  return <details className="nested-details"><summary>{t("View details", "查看详情")} ({fields.length})</summary>
    <dl>{fields.map(([field, item]) => <div key={field}><dt>{label(field)}</dt><dd>{detailValue(field, item)}</dd></div>)}</dl>
  </details>
}

function detailFields(value: object) {
  return Object.entries(value).filter(([, item]) => item != null && item !== "" && item !== "unknown" && item !== "—")
}

export function Details({ value }: { value: Record<string, unknown> }) {
  const fields = detailFields(value)
  if (!fields.length) return null
  return <dl className="details">{fields.map(([key, data]) => <div key={key}>
    <dt>{label(key)}</dt><dd>{detailValue(key, data)}</dd>
  </div>)}</dl>
}

export function Records({ value }: { value?: unknown }) {
  if (value == null) return <p className="empty">{t("No data returned.")}</p>
  const json = JSON.stringify(value, null, 2)
  return <><pre className="record">{friendlyText(json)}</pre>
    {hasOpaqueID(json) && <CopyValue value={json} caption={t("Copy original JSON", "复制原始 JSON")} />}</>
}

export function download(response: Response, filename: string) {
  return response.blob().then(blob => {
    const href = URL.createObjectURL(blob)
    const link = document.createElement("a")
    link.href = href
    link.download = filename
    link.click()
    setTimeout(() => URL.revokeObjectURL(href), 30000)
  })
}

export function time(value?: string | null) {
  if (!value) return "—"
  const parsed = new Date(value)
  return Number.isNaN(parsed.valueOf()) ? value : parsed.toLocaleString(locale())
}

export type Field = {
  name: string
  label: string
  type?: "text" | "number" | "password" | "checkbox" | "textarea" | "file"
  options?: { value: string; label?: string; disabled?: boolean }[]
  value?: string | boolean | number
  placeholder?: string
  required?: boolean
  min?: number
  max?: number
  note?: string
}
export type DialogConfig = {
  title: string
  submit?: string
  description?: string
  content?: ReactNode
  sheet?: boolean
  destructive?: boolean
  fields?: Field[] | ((values?: FormData) => Field[])
  act: (data: FormData) => Promise<unknown>
}

export function Dialog({ config, close }: { config: DialogConfig; close: () => void }) {
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const [values, setValues] = useState<FormData>()
  const previousFocus = useRef<HTMLElement | null>(null)
  const dynamic = typeof config.fields === "function"
  const fields = typeof config.fields === "function" ? config.fields(values) : config.fields
  const original = error instanceof PlatformError && error.effect === "unknown" ? error.operationId : undefined
  return <Root open onOpenChange={open => { if (!open && !busy) close() }}>
    <DialogContent placement={config.sheet ? "right" : "center"} animate={!config.sheet}
      className={config.sheet ? "form-sheet" : "form-dialog"} overlay={<DialogOverlay className="console-overlay legacy-form-overlay" />}
      onOpenAutoFocus={() => { previousFocus.current = document.activeElement as HTMLElement | null }}
      onCloseAutoFocus={event => {
        event.preventDefault()
        if (previousFocus.current?.isConnected) previousFocus.current.focus({ preventScroll: true })
      }}
      onEscapeKeyDown={event => { if (busy) event.preventDefault() }} onInteractOutside={event => { if (busy) event.preventDefault() }}
      showCloseButton={!busy} {...(config.description ? {} : { "aria-describedby": undefined })}>
      <DialogHeader><DialogTitle>{t(config.title)}</DialogTitle>
      {config.description && <DialogDescription>{t(config.description)}</DialogDescription>}</DialogHeader>
      {config.content}
      <form onChange={dynamic ? event => setValues(new FormData(event.currentTarget)) : undefined} onSubmit={event => {
        event.preventDefault()
        if (busy || original) return
        const form = new FormData(event.currentTarget)
        setBusy(true)
        setError(undefined)
        Promise.resolve().then(() => config.act(form)).then(close).catch(setError).finally(() => setBusy(false))
      }}>
        {fields?.map(field => <label key={field.name} className={field.type === "checkbox" ? "checkbox" : "field"}>
          <span>{t(field.label)}</span>
          {field.options ? <select name={field.name} defaultValue={String(field.value ?? "")} required={field.required}>
            {field.options.map(option => <option key={option.value} value={option.value} disabled={option.disabled}>{option.label ? t(option.label) : option.value}</option>)}
          </select>
            : field.type === "textarea" ? <textarea name={field.name} defaultValue={String(field.value ?? "")} required={field.required} rows={4} />
              : field.type === "checkbox" ? <input type="checkbox" name={field.name} defaultChecked={Boolean(field.value)} />
                : <input type={field.type ?? "text"} name={field.name} defaultValue={field.type === "file" ? undefined : String(field.value ?? "")} placeholder={field.placeholder} min={field.min} max={field.max} required={field.required} />}
          {field.note && <small>{t(field.note)}</small>}
        </label>)}
        <Callout error={error} onFollowOperation={close} />
        <DialogFooter><Button variant="outline" type="button" onClick={close} disabled={busy}>{t("Cancel")}</Button><Button variant={config.destructive ? "destructive" : "default"} type="submit" disabled={busy || Boolean(original)}>{busy ? t("Submitting…") : t(config.submit ?? config.title)}</Button></DialogFooter>
      </form>
    </DialogContent>
  </Root>
}

export const str = (data: FormData, field: string) => String(data.get(field) ?? "")
export const num = (data: FormData, field: string) => Number(str(data, field))
export const argv = (data: FormData) => {
  const command: unknown = JSON.parse(str(data, "argv"))
  if (!Array.isArray(command) || !command.length || command.some(arg => typeof arg !== "string")) {
    throw new Error(t("Enter a JSON array of command arguments."))
  }
  return command as string[]
}
