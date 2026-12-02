import { useState } from "react"
import type { FormEvent } from "react"
import { PlatformError } from "../../../../sdk/typescript/src/errors"
import { fixtureScene } from "../../api"
import { Callout, Section, useRemote } from "../../common"
import { locale, t } from "../../i18n"
import type { Actions } from "../../main"
import { Button } from "../../ui"
import styles from "./settings.module.css"

type Capacity = { vcpus: number; memory_mib: number; storage_bytes: number }
type Limits = {
  cpu_ratio: number; memory_ratio: number; storage_ratio: number
  max_ratios?: Partial<Record<"cpu_ratio" | "memory_ratio" | "storage_ratio", number>>
  physical: Capacity; effective: Capacity; broker_capacity?: Capacity; editable: boolean; revision: number
}
const path = "system/oversubscription"
const dimensions = [
  { ratio: "cpu_ratio", capacity: "vcpus", divisor: 1, unit: "vCPU" },
  { ratio: "memory_ratio", capacity: "memory_mib", divisor: 1024, unit: "GiB" },
  { ratio: "storage_ratio", capacity: "storage_bytes", divisor: 2 ** 30, unit: "GiB" },
] as const

function Editor({ data, actions, onSaved }: { data: Limits; actions: Actions; onSaved: (revision: number) => void }) {
  // Host-derived ratios can have more precision than a useful display value.
  // Only submit edited dimensions so rounding never changes another capacity.
  const defaults = dimensions.map(({ ratio }) => String(Number(data[ratio].toFixed(3))))
  const [draft, setDraft] = useState(defaults)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>()
  const names = [t("vCPU ratio", "vCPU 超分倍率"), t("Memory ratio", "内存超分倍率"), t("Storage ratio", "存储超分倍率")]
  const edited = (i: number) => Number(draft[i]) !== Number(defaults[i])
  const changed = draft.some((_, i) => edited(i))
  const valid = draft.every((value, i) => value !== "" && (!edited(i) || Number(value) >= 1 && Number(value) <= 16))
  async function save(event: FormEvent) {
    event.preventDefault()
    if (busy || !data.editable || !changed || !valid) return
    setBusy(true)
    setError(undefined)
    try {
      const body = Object.fromEntries(dimensions.flatMap(({ ratio }, i) => edited(i) ? [[ratio, Number(draft[i])]] : []))
      const result = await actions.mutate<Limits>(path, body, { method: "PATCH", revision: data.revision })
      onSaved(result.revision)
    } catch (problem) { setError(problem) } finally { setBusy(false) }
  }
  return <form className={styles.ratioForm} onSubmit={save}>
    <div className={styles.ratioFields}>{dimensions.map(({ ratio, capacity, divisor, unit }, i) => {
      const format = (value: number) => (value / divisor).toLocaleString(locale(), { maximumFractionDigits: 1 }) + " " + unit
      const physical = data.physical?.[capacity]
      const effective = data.effective?.[capacity]
      const requested = physical == null ? 0 : Math.round(physical * Number(draft[i]))
      // max_ratios describes effective capacity. The writable policy range is 1–16,
      // including on brokers that can currently deliver a lower multiple.
      const broker = data.broker_capacity?.[capacity]
      const limit = data.max_ratios?.[ratio] ?? (broker != null && physical ? Math.min(16, broker / physical) : 16)
      const ceiling = broker ?? (physical != null && limit < 16 ? Math.round(physical * limit) : Infinity)
      const preview = physical != null && Number(draft[i]) >= 1 && Number(draft[i]) <= 16 && edited(i)
      return <label className="field" key={ratio}><span>{names[i]}</span>
        <span className={styles.multiplier}><input name={ratio} type="number" min={Math.min(1, Number(defaults[i]))} max={Math.max(16, Number(defaults[i]))} data-effective-max={limit} step="any" required
          value={draft[i]} disabled={!data.editable || busy} onChange={event => {
            const next = [...draft]
            next[i] = event.target.value
            setDraft(next)
            onSaved(-1)
          }} /><span aria-hidden="true">×</span></span>
        {physical != null && <small>{t("Physical", "物理容量")} · {format(physical)}</small>}
        {effective != null && <small>{t("Effective", "生效容量")} · {format(effective)}</small>}
        <small aria-live="polite">{preview && <>{t("Estimated after saving", "保存后预计")} · {format(Math.min(requested, ceiling))}</>}</small>
        <small>{Number(draft[i]) <= 16 && requested > ceiling && <>{t("Limited by broker capacity")} · {Number(limit.toFixed(3))}×</>}</small>
      </label>
    })}</div>
    <Callout error={error} />
    <div className="actions">
      {data.editable ? <Button variant="primary" type="submit" disabled={busy || !valid || !changed}>
        {busy ? t("Saving…", "正在保存…") : t("Save ratios", "保存倍率")}
      </Button> : <span>{t("These ratios are read-only.", "当前倍率为只读。")}</span>}
    </div>
  </form>
}

export function Oversubscription({ actions, revision }: { actions: Actions; revision: number }) {
  const { data, error } = useRemote<Limits>(fixtureScene ? "" : path, revision)
  const [savedRevision, setSavedRevision] = useState(-1)
  const unavailable = fixtureScene || error instanceof PlatformError && [404, 405, 501].includes(error.status)
  return <Section title={t("Oversubscription ratios", "资源超分倍率")}>
    {unavailable ? <p>{t("This deployment does not provide adjustable capacity ratios.", "当前部署暂不支持调整资源超分倍率。")}</p>
      : data ? <Editor key={data.revision} data={data} actions={actions} onSaved={setSavedRevision} />
      : error ? <Callout error={error} /> : <p role="status">{t("Loading capacity…", "正在读取容量…")}</p>}
    {data && savedRevision === data.revision && <p role="status">{t("Ratios saved", "倍率已保存")}</p>}
  </Section>
}
