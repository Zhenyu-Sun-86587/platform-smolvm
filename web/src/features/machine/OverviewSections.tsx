import type { MachineNetworkPolicy } from "../../../../sdk/typescript/src/networks"
import type { Machine, Operation, Service } from "../../../../sdk/typescript/src"
import { machine as machinePath } from "../../../../sdk/typescript/src"
import { fixtureScene, useCollection } from "../../api"
import { Callout, label, num, time, useRemote } from "../../common"
import { friendlyText } from "../../display"
import { locale, t } from "../../i18n"
import type { Actions } from "../../main"
import { machineHref } from "../../routes"
import styles from "./detail.module.css"

export function Lineage({ machine, revision }: { machine: Machine; revision: number }) {
  const edges = useRemote<{ items: { child_machine_id: string; parent_machine_id: string }[] }>(machinePath(machine.machine_id) + "/dependencies", revision)
  const parentId = edges.data?.items.find(edge => edge.child_machine_id === machine.machine_id)?.parent_machine_id
  const parent = useRemote<Machine>(parentId ? machinePath(parentId) : "", revision)
  if (!edges.data) return null
  return <span className={styles.lineage}>{parentId ? t("Forked from") + " " + friendlyText(parent.data?.name || t("Parent machine")) : t("Standalone")} → {friendlyText(machine.name)}</span>
}

export function ActivityTimeline({ machine, revision }: { machine: Machine; revision: number }) {
  const operations = useCollection<Operation>("operations", revision)
  const day = 86_400_000
  const end = fixtureScene ? Date.parse(machine.observed_at || "") || Date.now() : Date.now()
  const start = end - day * 28
  const buckets = Array.from({ length: 28 }, () => [] as number[])
  const observations = [machine.last_user_activity_at, ...operations.items?.filter(op =>
    op.machine_id === machine.machine_id || op.source_machine_id === machine.machine_id).flatMap(op => [op.created_at, op.updated_at]) ?? []]
  for (const observation of observations) {
    const at = Date.parse(observation || "")
    if (at >= start && at <= end) buckets[Math.min(27, Math.floor((at - start) / day))].push(at)
  }
  const date = (stamp: number) => new Date(stamp).toLocaleDateString(locale(), { month: "short", day: "numeric" })
  return <section><h2 className={styles.sectionTitle}>{t("Usage · last 28 days")}</h2>
    <div className={styles.historyBar} role="img" aria-label={t("Days with recorded activity") + " · " + buckets.filter(bucket => bucket.length).length + " / 28"}>
      {buckets.map((bucket, i) => <i key={i} data-active={bucket.length > 0} title={date(start + i * day) + " · " + (bucket.length ? time(new Date(Math.max(...bucket)).toISOString()) : t("No recorded activity"))} />)}
    </div><div className={styles.historyDates}><span>{date(start)}</span><span>{t("Recorded activity")}</span><span>{date(end)}</span></div>
  </section>
}

export function SizePresets({ machine, actions }: { machine: Machine; actions: Actions }) {
  const current = machine.resources ?? machine.spec?.resources
  function resize(cpu?: number) {
    const memory = cpu ? cpu * 4096 : current?.memory_mib
    actions.dialog({ title: t("Resize machine"), submit: t("Apply"), fields: [
      { name: "cpu_count", label: "vCPU", type: "number", min: 1, required: true, value: cpu ?? current?.cpu_count },
      { name: "memory_mib", label: t("Memory (MiB)"), type: "number", min: 1, required: true, value: memory },
    ], act: form => {
      const values = { cpu_count: num(form, "cpu_count"), memory_mib: num(form, "memory_mib") }
      const resources = Object.fromEntries(Object.entries(values).filter(([key, value]) => value !== current?.[key as keyof typeof values]))
      if (!Object.keys(resources).length) return Promise.resolve()
      return actions.mutate(machinePath(machine.machine_id), { resources, expected_generation: machine.binding_generation }, { method: "PATCH", revision: machine.revision })
    } })
  }
  const presets = [1, 2, 4, 8]
  const selected = presets.find(cpu => cpu === current?.cpu_count && cpu * 4096 === current.memory_mib)
  return <section><h2 className={styles.sectionTitle}>{t("Size", "规格")}</h2><div className={styles.presets}>
    {presets.map(cpu => <button type="button" aria-pressed={selected === cpu} onClick={() => resize(cpu)} key={cpu}>{cpu} vCPU · {cpu * 4} GiB</button>)}
  </div><button className={styles.customSize} type="button" aria-pressed={!selected} onClick={() => resize()}>{t("Custom size")}{!selected && current && ` · ${current.cpu_count} vCPU · ${current.memory_mib / 1024} GiB`}</button></section>
}

export function OverviewLinks({ machine, revision }: { machine: Machine; revision: number }) {
  const jobs = useCollection<{ id: string }>("automations?" + new URLSearchParams({ machine_id: machine.machine_id }), revision)
  const services = useCollection<Service>(machinePath(machine.machine_id) + "/services", revision)
  const proxies = services.items?.filter(service => ["http", "https"].includes(service.protocol))
  const membership = useRemote<MachineNetworkPolicy>(machinePath(machine.machine_id) + "/networks", revision)
  const networks = membership.data?.networks ?? []
  const networkLabel = machine.network?.network_id ? t("Private network") : t("Default network")
  return <div className={styles.linkSections}>
    <section><h2 className={styles.sectionTitle}>{t("Automations")}</h2>
      <Callout error={jobs.error} /><a href={machineHref(machine.machine_id, "automations")}>{jobs.items?.length === 0 ? t("Set up an automation") : t("View automations")} ↗</a></section>
    <section><h2 className={styles.sectionTitle}>{t("Networking")}</h2>
      <div className={styles.networkBadges}><a href={machineHref(machine.machine_id, "networking")}>{networkLabel}</a>
        {networks.map(network => <a key={network} href={machineHref(machine.machine_id, "spec")}>{friendlyText(network)}</a>)}
        {machine.network?.mode && <a href={machineHref(machine.machine_id, "networking")}>{label(machine.network.mode)}</a>}</div></section>
    <section><h2 className={styles.sectionTitle}>{t("Proxies")}</h2>
      <Callout error={services.error} />{proxies?.length === 0 && <span>{t("No HTTP proxies configured")}</span>}
      {proxies?.map(proxy => <a key={proxy.service_id} href={machineHref(machine.machine_id, "networking")}>{friendlyText(proxy.name)} · {proxy.protocol.toUpperCase()} · {proxy.guest_port}</a>)}</section>
  </div>
}
