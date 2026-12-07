import { useEffect, useRef } from "react"
import { Plus } from "lucide-react"
import type { WarmPoolStatus, RuntimeProfile } from "../../../../sdk/typescript/src/index"
import { fixtureScene, useCollection } from "../../api"
import { Callout, num, str } from "../../common"
import { hasOpaqueID, runtimeOptionLabel } from "../../display"
import { t } from "../../i18n"
import type { Actions } from "../../main"
import { Button } from "../../ui"
import styles from "./settings.module.css"

type Template = { id?: string; template_id?: string; name: string; version: number; guest_release?: string; spec?: { boot_mode?: string; desktop_profile?: string; managed_ssh?: boolean } }
type Profile = { template_id: string; cpu_count: number; memory_mib: number; target_ready: number; runtime_instance_id?: string; memory_fork_profile?: string }
const path = "warm-pool/config"

function PoolCounts({ slot }: { slot: WarmPoolStatus }) {
  const counts = [
    { count: slot.ready_slots, label: t("Ready"), tone: "good" },
    { count: slot.warming_slots, label: t("Warming"), tone: "pending" },
    { count: slot.draining_slots, label: t("Cleaning up"), tone: "info" },
  ].filter(item => item.count > 0)
  return <div className={styles.poolCounts}>
    {counts.map(item => <span key={item.tone} className={`state ${item.tone}`}><i aria-hidden="true" />{item.label} {item.count}</span>)}
    {!counts.length && <span className="state neutral"><i aria-hidden="true" />{slot.status === "unavailable" ? t("Unavailable") : t("Idle") + " 0"}</span>}
    {typeof slot.preparation_ms === "number" && <small>{t("Prep", "准备耗时")} {(slot.preparation_ms / 1000).toFixed(1)}s</small>}
  </div>
}

export function WarmPoolProfiles({ templates, slots, configRevision, revision, actions, focus, busy, canManage = true, warm, drain }: {
  templates?: Template[]; slots?: (WarmPoolStatus & { target_ready?: number })[]; configRevision?: number
  revision: number; actions: Actions; focus: boolean; busy: boolean; canManage?: boolean
  warm: (slot: WarmPoolStatus) => void; drain: (slot: WarmPoolStatus) => void
}) {
  const editable = canManage && typeof configRevision === "number" && !fixtureScene
  const runtimes = useCollection<RuntimeProfile>(editable ? "runtime-profiles" : "", revision)
  const routes = (runtimes.items ?? []).filter(route => route.status === "registered" && route.boot_profiles?.includes("system-debian-v1"))
  const heading = useRef<HTMLHeadingElement>(null)
  useEffect(() => { if (focus) heading.current?.focus() }, [focus])
  const profiles: Profile[] = (slots ?? []).map(({ template_id, runtime_instance_id, cpu_count, memory_mib, memory_fork_profile, target_ready }) =>
    ({ template_id, runtime_instance_id, cpu_count, memory_mib, memory_fork_profile, target_ready: target_ready ?? 1 }))
  const choices = (templates ?? []).flatMap(template => {
    const value = template.template_id || template.id
    if (!value || template.spec?.boot_mode !== "system" || !template.spec.managed_ssh || template.guest_release !== "system-debian-v1") return []
    const name = template.name && !hasOpaqueID(template.name) ? template.name : t("System template", "系统模板")
    return [{ value, label: name, version: template.version }]
  })
  const templateOptions = choices.map(choice => ({
    ...choice,
    label: choices.some(other => other.value !== choice.value && other.label === choice.label)
      ? choice.label + " · v" + choice.version : choice.label,
  }))
  const nameOf = (profile: Profile, fallback?: string) => templateOptions.find(item => item.value === profile.template_id)?.label
    ?? (fallback && !hasOpaqueID(fallback) ? fallback : t("Unavailable template", "模板已不可用"))
  const save = (next: Profile[]) => actions.mutate(path, { profiles: next }, { method: "PUT", revision: configRevision })
  function edit(index?: number) {
    const previous = index === undefined ? undefined : profiles[index]
    const options = previous && !templateOptions.some(choice => choice.value === previous.template_id)
      ? [{ value: previous.template_id, label: nameOf(previous) }, ...templateOptions] : templateOptions
    actions.dialog({
      title: previous ? t("Edit warm pool profile", "编辑预热配置") : t("Add warm pool profile", "添加预热配置"),
      submit: t("Save profile", "保存配置"),
      fields: [
        { name: "template_id", label: t("Template", "模板"), value: previous?.template_id ?? choices[0]?.value, options, required: true },
        ...(routes.length > 1 ? [{ name: "runtime_instance_id", label: t("Runtime", "运行时"), required: true,
          value: previous?.runtime_instance_id ?? routes.find(route => route.worker_id === "local-worker")?.runtime_instance_id ?? routes[0].runtime_instance_id,
          options: routes.map((route, i) => ({ value: route.runtime_instance_id, label: runtimeOptionLabel(route, i, routes) })) }] : []),
        { name: "cpu_count", label: "vCPU", type: "number", min: 1, max: 255, value: previous?.cpu_count ?? 2, required: true },
        { name: "memory_mib", label: t("Memory (MiB)", "内存（MiB）"), type: "number", min: 128, value: previous?.memory_mib ?? 2048, required: true },
        { name: "target_ready", label: t("Target warm count", "目标预热数量"), type: "number", min: 0, max: 8, value: previous?.target_ready ?? 1, required: true,
          note: t("Set to 0 to pause warming this profile.", "设为 0 可暂停此配置的预热。") },
      ],
      act: form => {
        const profile = { ...previous, runtime_instance_id: str(form, "runtime_instance_id") || previous?.runtime_instance_id || routes[0]?.runtime_instance_id, template_id: str(form, "template_id"), cpu_count: num(form, "cpu_count"),
          memory_mib: num(form, "memory_mib"), target_ready: num(form, "target_ready") }
        return save(index === undefined ? [...profiles, profile] : profiles.map((old, i) => i === index ? profile : old))
      },
    })
  }
  return <section className={styles.poolProfiles} aria-labelledby="warm-profiles-title">
    <header><h3 ref={heading} id="warm-profiles-title" tabIndex={-1}>{t("Warm pool profiles", "预热配置")}</h3>
      {editable && <Button size="sm" disabled={!choices.length || profiles.length >= 16 || !runtimes.items} onClick={() => edit()}><Plus />{t("Add profile", "添加配置")}</Button>}
    </header>
    <Callout error={runtimes.error} />
    {editable && templates && !choices.length && <p>{t("A managed SSH system template without a desktop is required.", "需要支持托管 SSH 且不含桌面的系统模板。")}</p>}
    {(fixtureScene || slots && !editable) && <p>{t("This deployment does not support editing warm pool profiles.", "当前部署暂不支持编辑预热配置。")}</p>}
    {editable && !profiles.length && choices.length > 0 && <p>{t("Add a profile to keep machines of a selected size ready to start.", "添加配置后，即可为指定模板和规格提前准备机器。")}</p>}
    {slots && slots.length > 0 && <ul>{slots.map((slot, index) => {
      const profile = profiles[index]
      return <li key={[profile.template_id, profile.runtime_instance_id, profile.cpu_count, profile.memory_mib, profile.memory_fork_profile, index].join("/")}>
        <div><strong>{nameOf(profile, slot.template_name)}</strong><small>{profile.cpu_count} vCPU · {profile.memory_mib} MiB · {t(`Target ${profile.target_ready}`, `目标预热 ${profile.target_ready} 台`)}</small>
          <PoolCounts slot={slot} /></div>
        {canManage && <div className="actions"><Button size="sm" disabled={busy} onClick={() => warm(slot)}>{t("Warm", "预热")}</Button>
          <Button size="sm" disabled={busy} onClick={() => drain(slot)}>{t("Drain", "清空")}</Button>
          {editable && <>
            <Button size="sm" onClick={() => edit(index)}>{t("Edit", "编辑")}</Button>
            <Button size="sm" variant="ghost" onClick={() => actions.dialog({
              title: t("Remove warm pool profile", "移除预热配置"), submit: t("Remove", "移除"), destructive: true,
              description: t(`Remove the ${nameOf(profile)} profile (${profile.cpu_count} vCPU, ${profile.memory_mib} MiB)?`,
                `移除 ${nameOf(profile)} 的预热配置（${profile.cpu_count} vCPU，${profile.memory_mib} MiB）？`),
              act: () => save(profiles.filter((_, i) => i !== index)),
            })}>{t("Remove", "移除")}</Button>
          </>}
        </div>}
      </li>
    })}</ul>}
  </section>
}
