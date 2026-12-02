import { useEffect, useState } from "react"
import type { Machine, MachineMetrics } from "../../../../sdk/typescript/src/index"
import { machine as machinePath } from "../../../../sdk/typescript/src/index"
import { t } from "../../i18n"
import { Callout, useRemote } from "../../common"
import { fixtureScene, metricAvailability, metricNumber } from "../../api"
import styles from "./detail.module.css"

const units = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 })
const observationInterval = 5000
const maxGap = observationInterval * 4
const windowMs = 300_000
const definitions = [
  { field: "cpu_millis", unit: "ms" },
  { field: "memory_mb", unit: "MiB" },
  { field: "disk_used_mb", unit: "MiB" },
] as const
type MetricField = typeof definitions[number]["field"]
type Sample = { at: number; values: Partial<Record<MetricField, number>> }

function sampleOf(data: MachineMetrics | undefined) {
  if (!data) return undefined
  const values: Sample["values"] = {}
  for (const { field } of definitions) {
    const value = metricNumber(data[field])
    if (value !== undefined && !data.issues?.[field]) values[field] = value
  }
  return { at: Date.parse(data.observed_at ?? data.at ?? ""), values }
}

function plotSamples(source: Sample[] | undefined, sample: Sample) {
  const last = source?.at(-1)
  if (last && sample.at < last.at) return source!
  return [...(source ?? []).filter(point => point.at >= sample.at - windowMs && point.at < sample.at), sample]
}

const referenceSamples: Sample[] = [
  { cpu_millis: 15, memory_mb: 422, disk_used_mb: 1760 },
  { cpu_millis: 32, memory_mb: 421, disk_used_mb: 1760 },
  { cpu_millis: 50, memory_mb: 578, disk_used_mb: 1770 },
  { cpu_millis: 110, memory_mb: 581, disk_used_mb: 1790 },
  { cpu_millis: 130, memory_mb: 612, disk_used_mb: 1830 },
  { cpu_millis: 196, memory_mb: 706, disk_used_mb: 1860 },
  { cpu_millis: 240, memory_mb: 746, disk_used_mb: 1880 },
].map((values, index) => ({
  at: Date.UTC(2026, 10, 26, 0, 0, index * 15),
  values,
}))

export function ResourceUsage({ machine, revision }: { machine: Machine; revision: number }) {
  const [sampleRevision, setSampleRevision] = useState(0)
  const [history, setHistory] = useState<{ key: string; samples: Sample[] }>()
  const { data, error } = useRemote<MachineMetrics>(machinePath(machine.machine_id) + "/metrics", revision + sampleRevision)
  const status = metricAvailability(data, machine)
  const current = status === "available" || status === "partial"
  const sample = current ? sampleOf(data) : undefined
  const identity = JSON.stringify([machine.machine_id, machine.binding?.binding_id, machine.binding_generation,
    machine.binding?.incarnation_id, machine.binding?.execution_epoch, data?.source, data?.scope])
  const seriesFixture = current && (fixtureScene === "37" || fixtureScene === "44")
  const samples = seriesFixture ? referenceSamples
    : current && sample && !Number.isNaN(sample.at) ? history?.key === identity ? history.samples : [sample] : []

  useEffect(() => {
    if (fixtureScene) return
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") setSampleRevision(value => value + 1)
    }, observationInterval)
    return () => clearInterval(timer)
  }, [])

  useEffect(() => {
    if (seriesFixture) return
    if (!current) {
      if (data || error) setHistory(undefined)
      return
    }
    if (!sample || Number.isNaN(sample.at)) return
    setHistory(previous => {
      const prior = previous?.key === identity ? previous.samples : undefined
      const last = prior?.at(-1)
      if (last?.at === sample.at && JSON.stringify(last.values) === JSON.stringify(sample.values)) return previous
      return { key: identity, samples: plotSamples(prior, sample) }
    })
  }, [current, data, error, identity, seriesFixture])

  const resources = machine.resources ?? machine.spec?.resources
  const clock = fixtureScene && samples.length ? samples[samples.length - 1].at : Date.now()
  const recent = samples.filter(point => point.at >= clock - windowMs && point.at <= clock + observationInterval)
  const live = !!recent.length && clock - recent[recent.length - 1].at <= maxGap && current && !error
  const capacities = [resources?.cpu_count, resources?.memory_mib, (metricNumber(data?.disk_gb) ?? resources?.storage_gib ?? 0) * 1024 || undefined]
  return <section aria-labelledby="machine-usage-title">
    <div className={styles.metricsHead}><h2 className={styles.sectionTitle} id="machine-usage-title">{t("Resource usage · last 5 min")}</h2>
      {live && <span className={styles.live}>● {t("Live")}</span>}</div>
    <Callout error={error} />
    <div className={styles.metrics}>{definitions.map(({ field }, i) => {
      const capacity = capacities[i]
      const points = recent.map((point, index) => {
        const raw = point.values[field]
        const previous = recent[index - 1]
        const prevCPU = previous?.values.cpu_millis
        const elapsed = previous ? point.at - previous.at : 0
        const used = field !== "cpu_millis" ? raw : raw != null && prevCPU != null && raw >= prevCPU && elapsed > 0 && elapsed <= maxGap
          ? (raw - prevCPU) / elapsed : undefined
        return { at: point.at, used }
      })
      const used = live ? points.at(-1)?.used : undefined
      const divisor = i === 0 ? 1 : 1024
      const unit = i === 0 ? "vCPU" : "GiB"
      const name = ["CPU", "MEM", "DSK"][i]
      const missing = data?.issues?.[field] || status === "unavailable" ? t("Unavailable") : status === "stale" ? t("Stale") : t("Awaiting sample")
      const paths: string[][] = []
      let path: string[] = []
      for (const [index, point] of points.entries()) {
        if (point.used == null || !capacity || index > 0 && point.at - points[index - 1].at > maxGap) path = []
        if (point.used == null || !capacity) continue
        if (!path.length) paths.push(path)
        const x = Math.max(0, Math.min(240, 240 * (point.at - clock + windowMs) / windowMs))
        path.push(x.toFixed(1) + "," + (35 - 33 * Math.min(1, point.used / capacity)).toFixed(1))
      }
      return <div className={styles.metric} data-metric={name} key={field}>
        <h3>{name}</h3><div className={styles.reading}><strong>{used != null ? units.format(used / divisor) : "—"}
          <small> / {capacity == null ? "—" : units.format(capacity / divisor)} {unit}</small></strong>
          <span>{used != null && capacity ? Math.round(100 * used / capacity) + "%" : missing}</span></div>
        <svg viewBox="0 0 240 36" preserveAspectRatio="none" role="img" aria-label={name + " · " + t("Last 5 minutes")}>
          {paths.map(segment => {
            const first = segment[0].split(","), last = segment[segment.length - 1].split(",")
            return <g key={segment[0]}><polygon points={[first[0] + ",36", ...segment, last[0] + ",36"].join(" ")} fill="currentColor" opacity=".17" />
              <polyline points={segment.join(" ")} fill="none" stroke="currentColor" strokeWidth="1.3" vectorEffect="non-scaling-stroke" />
              <circle cx={last[0]} cy={last[1]} r="1.3" fill="currentColor" /></g>
          })}
        </svg><footer><span>{t("5 min ago")}</span><span>{t("Now")}</span></footer>
      </div>
    })}</div>
  </section>
}
