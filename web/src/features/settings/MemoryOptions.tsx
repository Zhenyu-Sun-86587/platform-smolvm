import { useEffect, useState } from "react"
import { Callout, Section, useRemote } from "../../common"
import { locale, t } from "../../i18n"
import type { Actions } from "../../main"
import { SettingsSwitch } from "./SettingsSwitch"
import styles from "./settings.module.css"

type Option = "hugepage_2mb" | "trusted_ksm"
type MemorySettings = Record<Option, boolean> & {
  revision: number
  editable: boolean
  pending_apply?: boolean
  capabilities: { thp_available: boolean; kernel_cow_pmd_supported: boolean; ksm_available: boolean; worker_rpc_supported: boolean }
  telemetry: { ksm_active: boolean; saved_mib: number }
}

const path = "system/memory-options"

export function MemoryOptions({ actions, revision }: { actions: Actions; revision: number }) {
  const [poll, setPoll] = useState(0)
  const remote = useRemote<MemorySettings>(path, revision + poll)
  const [saved, setSaved] = useState<MemorySettings>()
  const [busy, setBusy] = useState<Option>()
  const [error, setError] = useState<unknown>()
  const data = remote.data && saved && saved.revision > remote.data.revision ? saved : remote.data
  const shouldPoll = Boolean(remote.error || data?.pending_apply || data?.trusted_ksm || data?.telemetry.ksm_active)
  useEffect(() => {
    const onVisible = () => {
      if (document.visibilityState === "visible") setPoll(n => n + 1)
    }
    document.addEventListener("visibilitychange", onVisible)
    const timer = shouldPoll ? window.setInterval(() => {
      if (document.visibilityState === "visible") setPoll(n => n + 1)
    }, 15000) : undefined
    return () => {
      if (timer !== undefined) window.clearInterval(timer)
      document.removeEventListener("visibilitychange", onVisible)
    }
  }, [shouldPoll])
  async function toggle(option: Option) {
    if (!data?.editable || busy) return
    setBusy(option)
    setError(undefined)
    try {
      setSaved(await actions.mutate<MemorySettings>(path, { [option]: !data[option] }, { method: "PATCH", revision: data.revision }))
    } catch (problem) {
      setError(problem)
      setPoll(n => n + 1)
    } finally { setBusy(undefined) }
  }

  function row(option: Option, title: string, description: string, pill: string) {
    if (!data) return null
    return <div className={styles.memoryRow}>
      <div><strong>{title}</strong> <span className="state neutral">{pill}</span>
        <p id={option + "-description"}>{description}</p></div>
      <SettingsSwitch label={title} description={option + "-description"} checked={data[option]}
        disabled={!!busy || !data.editable} onChange={() => void toggle(option)} />
    </div>
  }
  return <Section title={t("Memory & Kernel Optimizations")}>
    <Callout error={error ?? remote.error} />
    {!data && !remote.error && <p role="status">{t("Loading memory options…")}</p>}
    {data && <>
      {row("hugepage_2mb", t("2 MiB Large Pages (THP / PMD)"), t("For large VMs, 2 MiB pages reduce KVM secondary page-table overhead by about 84%. The 6.18.65 CoW kernel also supports 2 MiB zero-copy sharing. On stock kernels the first warm fork takes longer. Off by default."),
        data.capabilities.kernel_cow_pmd_supported ? t("CoW 2 MiB PMD ready") : data.capabilities.thp_available ? t("Native THP only") : t("Host unsupported"))}
      {row("trusted_ksm", t("Pressure-Triggered Trusted KSM"), t("Only standalone Native machines in this trusted self-hosted workspace are eligible. Scanning uses no CPU while idle. At sustained memory pressure of 65% or higher, it slowly merges duplicate 4 KiB pages. It excludes large-page and Kernel CoW donor machines. Off by default."),
        (data.capabilities.ksm_available ? t("Kernel supports KSM") : t("CONFIG_KSM unavailable")) + (data.telemetry.ksm_active ? " · " +
          t("Running · {mib} MiB saved").replace("{mib}", data.telemetry.saved_mib.toLocaleString(locale(), { minimumFractionDigits: 1, maximumFractionDigits: 1 })) : ""))}
      {data.hugepage_2mb && data.trusted_ksm && <p className="muted">{t("With both enabled, standalone Native leaf machines use KSM on 4 KiB pages and Kernel CoW machines use 2 MiB PMD sharing.")}</p>}
      {data.pending_apply && <p role="status">{t("Preferences saved. Waiting for the local worker to apply them.")}</p>}
      {!data.capabilities.worker_rpc_supported && <p className="muted">{t("Preferences are saved on the platform. Live application requires a compatible local worker.")}</p>}
      {busy && <p role="status">{t("Saving…", "正在保存…")}</p>}
    </>}
  </Section>
}
