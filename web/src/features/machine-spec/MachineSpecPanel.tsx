import { friendlyText } from "../../display"
import { t } from "../../i18n"
import { useEffect, useState } from "react"
import type { FormEvent } from "react"
import { FileDown, Plus } from "lucide-react"
import { PlatformError } from "../../../../sdk/typescript/src/index"
import type { Operation } from "../../../../sdk/typescript/src/index"
import {
  MachineSpecsResource, machineSpecPath,
} from "../../../../sdk/typescript/src/machine-spec"
import type {
  MachineLabelPatch, MachineLabels, MachineSpecPatch, MachineSpecPlan, MachineSpecResult, MachineSpecView, SpecChange, SpecExpectation,
} from "../../../../sdk/typescript/src/machine-spec"
import { api, Callout, Details, download, label, Section, segment, State, str, time, useRemote } from "../../common"
import type { Actions } from "../../main"
import { Button, Skeleton } from "../../ui"

const specs = new MachineSpecsResource(api)
const missingResource = (error: unknown) => error instanceof PlatformError && error.status === 404
const shownValue = (value: unknown) => value === undefined ? "—" : friendlyText(JSON.stringify(value))

type Props = { machine: { machine_id: string }; actions: Actions; revision: number }
type View = "current" | "created"
type Planned = { patch: MachineSpecPatch; plan: MachineSpecPlan }

export function MachineSpecPanel({ machine, actions, revision }: Props) {
  const id = machine.machine_id
  const path = machineSpecPath(id)
  const { data: spec, error } = useRemote<MachineSpecView>(path, revision)
  const [view, setView] = useState<View>("current")
  const [yaml, setYAML] = useState<{ key: string; text?: string; error?: unknown }>()
  const [draft, setDraft] = useState("")
  const [planned, setPlanned] = useState<Planned>()
  const [result, setResult] = useState<MachineSpecResult>()
  const [actionError, setActionError] = useState<unknown>()
  const [pending, setPending] = useState<"plan" | "apply" | undefined>()
  const observesResourceChange = result?.status === "pending" && spec?.revision === result.spec.revision &&
    result.plan.changes?.some(change => change.path.startsWith("size."))
  const operation = result?.operation ?? (observesResourceChange ? spec?.observed.operation : undefined)
  const observedOperation = useRemote<Operation>(operation?.operation_id ? `operations/${segment(operation.operation_id)}` : "", revision)
  const currentOperation = observedOperation.data ?? operation
  const yamlKey = `${id}/${view}/${spec?.revision}`
  const canShowYAML = Boolean(spec && (view === "current" || spec.created))
  useEffect(() => {
    if (!canShowYAML) return
    const abort = new AbortController()
    specs.exportYAML(id, view, abort.signal).then(response => response.text()).then(text => {
      if (!abort.signal.aborted) setYAML({ key: yamlKey, text })
    }).catch(error => {
      if (!abort.signal.aborted) setYAML({ key: yamlKey, error })
    })
    return () => abort.abort()
  }, [id, view, yamlKey, canShowYAML])
  const shownYAML = yaml?.key === yamlKey ? yaml : undefined
  const stale = Boolean(planned && spec && (planned.plan.revision !== spec.revision || planned.plan.hash !== spec.hash))
  const precondition = (value: { revision: number; hash: string }): SpecExpectation => ({
    expected_revision: value.revision,
    ...(value.hash ? { expected_hash: value.hash } : {}),
  })

  const preview = async (event: FormEvent) => {
    event.preventDefault()
    if (!spec || pending) return
    setPending("plan")
    setActionError(undefined)
    setPlanned(undefined)
    setResult(undefined)
    try {
      const patch = await specs.validateYAML(draft, "patch")
      const plan = await specs.plan(id, patch, precondition(spec))
      setPlanned({ patch, plan })
    } catch (error) {
      setActionError(error)
      if (error instanceof PlatformError && error.code === "REVISION_CONFLICT") actions.refresh()
    } finally {
      setPending(undefined)
    }
  }

  const apply = async () => {
    if (!planned || stale || !planned.plan.applicable || pending) return
    setPending("apply")
    setActionError(undefined)
    try {
      const expected = precondition(planned.plan)
      const outcome = await actions.mutate<MachineSpecResult>(path, { patch: planned.patch, ...expected }, { method: "PATCH" })
      setResult(outcome)
      setPlanned(undefined)
      if (outcome.status !== "refused") setDraft("")
    } catch (error) {
      setActionError(error)
      if (error instanceof PlatformError && error.code === "REVISION_CONFLICT") {
        setPlanned(undefined)
        actions.refresh()
      }
    } finally {
      setPending(undefined)
    }
  }

  const retryPackage = (index: number) => {
    actions.dialog({
      title: t(`Retry package ${index + 1}`, `重试软件包 ${index + 1}`),
      submit: t("Retry"),
      act: async () => actions.mutate(path + "/packages/retry", { index }),
    })
  }

  return <>
    {missingResource(error) ? <p role="status">{t("Machine Spec is unavailable for this machine.")}</p> : <Callout error={error} />}
    {!spec && !error && <Skeleton className="h-24" />}
    {spec && <>
      <Section title={t("Machine Spec")} actions={<>
        <label className="field"><span>{t("Version")}</span><select value={view} onChange={event => setView(event.target.value as View)}>
          <option value="current">{t("Current")}</option><option value="created">{t("As created")}</option>
        </select></label>
        <Button variant="secondary" disabled={!canShowYAML} onClick={() => {
          setActionError(undefined)
          void specs.exportYAML(id, view).then(response => download(response, `machine-spec-${view}.yaml`)).catch(setActionError)
        }}><FileDown size={15} /> {t("Export YAML")}</Button>
      </>}>
        <Details value={{ revision: spec.revision, ...(spec.adopted_at ? { adopted_at: time(spec.adopted_at) } : {}),
          ...(spec.delete_at ? { delete_at: time(spec.delete_at) } : {}) }} />
        {spec.expiry_error && <p role="status">{friendlyText(spec.expiry_error)}</p>}
        <details className="disclosure"><summary>{t("Technical details", "技术详情")}</summary>
        <Details value={{ hash: spec.hash }} />
        {canShowYAML ? <>
          <p className="muted">{t("YAML omits inline environment values and keeps secret references.")}</p>
          <Callout error={shownYAML?.error} />
          {shownYAML?.text !== undefined && <pre className="record">{friendlyText(shownYAML.text)}</pre>}
          {!shownYAML && <p role="status">{t("Loading YAML…")}</p>}
        </> : <p>{t("This machine has no recorded creation Spec.")}</p>}
        </details>
      </Section>
      <Section title={t("Plan and apply")}>
        <form onSubmit={preview}>
          <label className="field"><span>{t("YAML merge patch")}</span>
            <textarea rows={7} value={draft} spellCheck={false} disabled={pending !== undefined} required onChange={event => {
              setDraft(event.target.value)
              setPlanned(undefined)
              setResult(undefined)
              setActionError(undefined)
            }} />
          </label>
          <p className="muted">{t("Maps merge by key. Lists replace the entire list. Use null to clear an editable field.")}</p>
          <div className="actions">
            <Button type="submit" variant="secondary" disabled={!draft.trim() || pending !== undefined}>{pending === "plan" ? t("Planning…") : t("Preview changes")}</Button>
            {planned && <Button type="button" disabled={!planned.plan.applicable || !planned.plan.changes?.length || stale || pending !== undefined}
              onClick={() => void apply()}>{pending === "apply" ? t("Applying…") : t("Apply changes")}</Button>}
          </div>
        </form>
        <Callout error={actionError} />
        {stale && <p role="status">{t("The Spec changed after this preview. Preview again before applying.")}</p>}
        {planned && <>
          {!planned.plan.applicable && <p role="status">{t("The platform refused this patch.")}</p>}
          <Changes changes={planned.plan.changes} />
        </>}
        {result && <div aria-live="polite">
          <p>{t("Apply receipt")} <SpecStatus value={result.status} /></p>
          {result.status === "superseded" && <p>{t("A newer Spec revision is active.")}</p>}
          <Changes changes={result.plan.changes} />
          {currentOperation && <div>
            <p><a href={`#/operations/${segment(currentOperation.operation_id)}`}>{t("Runtime operation")}</a>{" "}
              <State value={currentOperation.state} /></p>
            {currentOperation.error?.message && <p role="status">{friendlyText(currentOperation.error.message)}</p>}
            {currentOperation.effect && <p>{t("Runtime effect")} {label(currentOperation.effect)}</p>}
          </div>}
          <Callout error={observedOperation.error} />
        </div>}
      </Section>
      <Section title={t("Observed configuration")}>
        {spec.observed.resource_error && <p role="status">{friendlyText(spec.observed.resource_error)}</p>}
        <Details value={{ power: spec.observed.power, resource_source: spec.observed.resource_source,
          resources: spec.observed.resources, networks: spec.observed.networks,
          lifecycle: spec.observed.lifecycle, environment_revision: spec.observed.environment_revision }} />
      </Section>
      <Section title={t("Bootstrap commands")}>
        {!spec.packages?.length && <p>{t("No bootstrap commands.")}</p>}
        <div className="rows">{spec.packages?.map(pkg => <div className="row" key={pkg.index}>
          <strong>{t("Command")} {pkg.index + 1}</strong>
          <code>{pkg.command}</code>
          <State value={pkg.state} />
          <span>{t("Attempts")} {pkg.attempts}</span>
          {pkg.task_id && <a href={`#/machines/${segment(id)}/automations/${segment(pkg.task_id)}`}>{t("Task output")}</a>}
          {pkg.operation_id && <a href={`#/operations/${segment(pkg.operation_id)}`}>{t("Task operation")}</a>}
          {pkg.error && <span role="status">{friendlyText(pkg.error)}</span>}
          {pkg.stdout && <pre className="record" aria-label={t("Standard output")}>{pkg.stdout}</pre>}
          {pkg.stderr && <pre className="record" aria-label={t("Standard error")}>{pkg.stderr}</pre>}
          {pkg.state === "failed" && <Button variant="secondary" onClick={() => retryPackage(pkg.index)}>{t("Retry")}</Button>}
        </div>)}</div>
      </Section>
    </>}
    <MachineLabelsPanel id={id} revision={revision} actions={actions} />
  </>
}

function SpecStatus({ value }: { value: SpecChange["effect"] | MachineSpecResult["status"] }) {
  const tone = {
    live: "good", reboot_recommended: "pending", reboot: "pending", refused: "bad",
    applied: "good", pending: "pending", partial: "bad", superseded: "neutral", unknown: "pending",
  }[value]
  return <span className={`state ${tone}`} data-state-value={value}><i aria-hidden="true" />{label(value)}</span>
}

function Changes({ changes }: { changes: SpecChange[] | null }) {
  if (!changes?.length) return <p>{t("No field changes.")}</p>
  return <div className="rows" aria-label={t("Spec changes")}>
    {changes.map(change => <div className="row" key={change.path}>
      <code>{change.path}</code>
      <SpecStatus value={change.effect} />
      {change.reason && <span>{friendlyText(change.reason)}</span>}
      {(change.before !== undefined || change.after !== undefined) && <span>
        <code>{shownValue(change.before)}</code> → <code>{shownValue(change.after)}</code>
      </span>}
    </div>)}
  </div>
}

export function MachineLabelsPanel({ id, revision, actions }: { id: string; revision: number; actions: Actions }) {
  const path = `machines/${segment(id)}/labels`
  const { data, error } = useRemote<MachineLabels>(path, revision)
  const save = (labels: MachineLabelPatch, expected: MachineLabels) =>
    actions.mutate(path, {
      ...labels, expected_revision: expected.revision, ...(expected.hash ? { expected_hash: expected.hash } : {}),
    }, { method: "PATCH" })
  const edit = (key?: string) => {
    if (!data) return
    actions.dialog({
      title: key === undefined ? t("Set label") : t(`Edit ${key}`, `编辑 ${key}`),
      submit: t("Save"),
      fields: [
        ...(key === undefined ? [{ name: "key", label: t("Key"), required: true }] : []),
        { name: "value", label: t("Value"), value: key === undefined ? "" : data.labels?.[key] },
      ],
      act: async form => save({ set: { [key ?? str(form, "key").trim()]: str(form, "value") } }, data),
    })
  }
  const remove = (key: string) => {
    if (!data) return
    actions.dialog({ title: t(`Remove ${key}`, `移除 ${key}`), submit: t("Remove"), destructive: true,
      act: async () => save({ remove: [key] }, data) })
  }
  const replace = () => {
    if (!data) return
    actions.dialog({
      title: t("Replace all labels"),
      submit: t("Replace labels"),
      fields: [{ name: "labels", label: t("Labels as a JSON object"), type: "textarea",
        value: JSON.stringify(data.labels, null, 2), required: true }],
      act: async form => {
        const labels: unknown = JSON.parse(str(form, "labels"))
        if (!labels || typeof labels !== "object" || Array.isArray(labels) ||
            Object.values(labels).some(value => typeof value !== "string")) {
          throw new Error(t("Enter an object with string values."))
        }
        return save({ replace_all: labels as Record<string, string> }, data)
      },
    })
  }
  const entries = Object.entries(data?.labels ?? {}).sort(([left], [right]) => left.localeCompare(right))
  return <Section title={t("Labels")} actions={<>
    <Button variant="secondary" disabled={!data} onClick={replace}>{t("Replace all")}</Button>
    <Button variant="secondary" disabled={!data} onClick={() => edit()}><Plus size={15} /> {t("Set label")}</Button>
  </>}>
    <Callout error={error} />
    {!data && !error && <Skeleton className="h-12" />}
    {data && !entries.length && <p>{t("No labels on this machine.")}</p>}
    <div className="rows">{entries.map(([key, value]) => <div className="row" key={key}>
      <code>{key}</code><span>{value || t("Empty value")}</span>
      <Button variant="secondary" onClick={() => edit(key)}>{t("Edit")}</Button>
      <Button variant="ghost" onClick={() => remove(key)}>{t("Remove")}</Button>
    </div>)}</div>
  </Section>
}
