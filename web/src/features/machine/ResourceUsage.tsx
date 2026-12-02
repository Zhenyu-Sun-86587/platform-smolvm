import { useEffect, useState } from "react"
import type { Machine, MachineMetrics } from "../../../../sdk/typescript/src/index"
import { machine as machinePath } from "../../../../sdk/typescript/src/index"
import { t } from "../../i18n"
import { Callout, machinePowerState, State, time, useRemote } from "../../common"
import { fixtureScene, metricAvailability, metricNumber } from "../../api"
import styles from "./detail.module.css"

const units = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 })
const observationInterval = 15000
const maxGap = observationInterval * 4
const maxSamples = 24
const definitions = [
  { field: "cpu_millis", unit: "ms" },
  { field: "memory_mb", unit: "MiB" },
  { field: "disk_used_mb", unit: "MiB" },
] as const
type MetricField = typeof definitions[number]["field"]
type Sample = { at: number; values: Partial<Record<MetricField, number>> }

function measure(raw: number | undefined, unit: string) {
  return raw === undefined ? undefined : units.format(raw) + " " + unit
}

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
  if (!last || sample.at <= last.at || sample.at - last.at > maxGap) return [sample]
  return [...(source ?? []), sample].slice(-maxSamples)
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

  const timestamp = data?.observed_at ?? data?.at
  const resources = machine.resources ?? machine.spec?.resources
  const capacity = resources?.memory_mib
  const capacityLabel = capacity === undefined ? "" : capacity >= 1024 ? units.format(capacity / 1024) + " GiB" : capacity + " MiB"
  const power = machinePowerState(machine)
  const guest = machine.health?.guest_management ?? machine.guest_management_status
  return <section aria-labelledby="machine-usage-title">
    <div className={styles.metricsHead}>
      <h2 className={styles.sectionTitle} id="machine-usage-title">{t("Resource usage", "资源用量")}</h2>
      {timestamp && <time dateTime={timestamp}>{time(timestamp)}</time>}
    </div>
    <Callout error={error} />
    <div className={styles.metrics}>
      {definitions.map(({ field, unit }) => {
        const value = sample?.values[field]
        if (value === undefined) return null
        const name = field === "cpu_millis" ? t("CPU time", "CPU 时间") : field === "memory_mb" ? t("Memory usage", "内存用量") : t("Disk usage", "磁盘用量")
        const cpu = field === "cpu_millis"
        const withCapacity = field === "memory_mb" && capacity !== undefined && capacity > 0
        return <div className={styles.metric} key={field}>
          <h3>{name}</h3>
          <strong>{cpu ? units.format(value / 1000) + "s" : units.format(value) + " MiB"}
            {withCapacity && <small> / {capacityLabel} · {Math.round(100 * value / capacity)}%</small>}</strong>
          {cpu ? <small>{t("Total CPU time consumed", "累计使用的 CPU 时间")}</small>
            : withCapacity ? <progress aria-label={name} max={capacity} value={Math.min(value, capacity)} />
            : field === "disk_used_mb" && <SamplePlot samples={samples} field={field} name={name} unit={unit} />}
        </div>
      })}
      {power && power !== "unknown" && <div className={styles.metric}><h3>{t("State", "运行状态")}</h3><State value={power} /></div>}
      {guest && guest !== "unknown" && <div className={styles.metric}><h3>{t("Guest health", "客户机健康状态")}</h3><State value={guest} /></div>}
    </div>
  </section>
}

function SamplePlot({ samples, field, name, unit }: { samples: Sample[]; field: MetricField; name: string; unit: string }) {
  const points = samples.flatMap(sample => {
    const value = sample.values[field]
    return value === undefined ? [] : [value]
  })
  if (points.length < 2) return null
  const max = Math.max(...points, 1)
  const first = samples[0]?.at ?? 0
  const duration = (samples.at(-1)?.at ?? first) - first
  const coords = samples.map(({ at, values }) => {
    const value = values[field]
    if (value === undefined) return undefined
    const x = duration ? 4 + 112 * (at - first) / duration : 60
    const y = 26 - 21 * value / max
    return { x, y, value, at }
  })
  return <div className={styles.metricGrid}>
    {points.length > 0 && <svg viewBox="0 0 120 30" preserveAspectRatio="none" role="img"
      aria-label={t(`${points.length} ${name} observations (${unit})`, `${name} · ${points.length} 个采样（${unit}）`)}>
      {coords.map((point, index) => {
        if (!point) return null
        const previous = coords[index - 1]
        const bridges = previous && (field !== "cpu_millis" || point.value >= previous.value)
        return <g key={point.at}>
          {bridges && <line x1={previous.x} y1={previous.y} x2={point.x} y2={point.y} stroke="currentColor" strokeWidth="1.4" />}
          <circle cx={point.x} cy={point.y} r={1.3} fill="currentColor">
            <title>{measure(point.value, unit)} · {time(new Date(point.at).toISOString())}</title>
          </circle>
        </g>
      })}
    </svg>}
  </div>
}
