import { t } from "./i18n"
import type { RuntimeProfile } from "../../sdk/typescript/src/index"

// Match platform-generated references, including those embedded in hostnames and errors.
const opaqueID = /\b(?:sha256:[a-z0-9+/=_-]{8,}|(?:[a-z][a-z\d]*_)*(?:[a-f\d]{8}-(?:[a-f\d]{4}-){3}[a-f\d]{12}|[a-f\d]{12,})|(?:m|s|op)_[a-f\d]{8,})\b/i

export const hasOpaqueID = (value: string) => opaqueID.test(value)

export function friendlyText(value?: string | null) {
  return (value ?? "").replace(new RegExp(opaqueID, "gi"), id => {
    if (/^m_/i.test(id)) return t("machine", "机器")
    if (/^op_/i.test(id)) return t("operation", "操作")
    return t("resource", "资源")
  })
}

export function machineCLIArg(name: string, ssh = false) {
  // SSH resolves a plain display name. Other subcommands require an explicit name reference.
  const ref = ssh && !/^(?:-|m_|name:)/.test(name) ? name : "name:" + name
  return /^[a-zA-Z0-9._:-]+$/.test(ref) ? ref : "'" + ref.replaceAll("'", "'\\''") + "'"
}

export function runtimeLabel(profile: RuntimeProfile, index: number) {
  const profiles = profile.boot_profiles ?? []
  const debian = profiles.map(name => /^system-debian-(v[0-9]+)$/i.exec(name)).find(Boolean)
  if (debian) return t("Debian System Runtime", "Debian 系统运行时") + " · " + debian[1]
  if (profiles.includes("system")) return t("System runtime", "系统运行时")
  const oci = profiles.map(name => /^oci(?:-(v[0-9]+))?$/i.exec(name)).find(Boolean)
  if (oci) return [t("OCI runtime", "OCI 运行时"), oci[1]].filter(Boolean).join(" · ")
  return t(`Runtime ${index + 1}`, `运行时 ${index + 1}`)
}

export function runtimeOptionLabel(profile: RuntimeProfile, index: number, profiles: RuntimeProfile[]) {
  const worker = profile.worker_id
  const parts = [runtimeLabel(profile, index)]
  if (worker && !hasOpaqueID(worker)) parts.push(worker)
  if (profiles.length > 1) parts.push("#" + (index + 1))
  return parts.join(" · ")
}
