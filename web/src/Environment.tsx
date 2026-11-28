import { LockKeyhole, Plus } from "lucide-react"
import { useState } from "react"
import type { Machine } from "../../sdk/typescript/src/index"
import { api } from "./api"
import { Callout, Section, State, segment, str, useRemote } from "./common"
import type { Actions } from "./main"
import { Button, PageHeader, Skeleton } from "./ui"

type Scope = "global" | "unattached"
type Kind = "env" | "secret"
type Reference = { kind: Kind; name: string; scope: Scope }
type Entry = Reference & { value?: string; version: number; status: string; domains?: string[]; replace_in?: string[] }
type Catalog = { revision: number; items: Entry[] }
type Config = { env?: Record<string, string>; bindings?: Record<string, Reference> }
type MachineEnvironment = {
  revision: { catalog: number; machine: number }
  configuration: Config
  effective: { variable: string; kind: Kind; name: string; scope: Scope | "machine"; status: string; version?: number; delivery?: "host_bound" }[]
}

type DeliveryResult = { host_bound_delivery?: "applied" | "pending" }
type Trust = {
  status: "not_configured" | "execution_required" | "trust_required" | "installed" | "unavailable"
  reason_code?: string
  machine_revision: number
  execution_epoch?: number
}

const hostBoundParts = ["url", "headers", "body"]
const list = (value: string) => value.split(/[\s,]+/).filter(Boolean)

const scopeOptions = [{ value: "global", label: "Global" }, { value: "unattached", label: "Unattached" }]
const scopeLabel = (scope: string) => scope === "global" ? "Global" : scope === "unattached" ? "Unattached" : "Machine"
const identity = (entry: Reference) => `${entry.kind}/${entry.scope}/${entry.name}`
const entryPath = (entry: Reference) => "environment/" + identity({ ...entry, name: segment(entry.name) })

export function EnvironmentPage({ actions, revision, machines }: { actions: Actions; revision: number; machines?: Machine[] }) {
  const catalog = useRemote<Catalog>("environment", revision)
  const [machine, setMachine] = useState("")
  const [delivery, setDelivery] = useState<DeliveryResult["host_bound_delivery"]>()
  const edit = (kind: Kind, entry?: Entry) => {
    const current = catalog.data
    if (!current) return
    const secret = kind === "secret"
    actions.dialog({
      title: entry ? (secret ? `Rotate ${entry.name}` : `Edit ${entry.name}`) : secret ? "Add secret" : "Add variable",
      submit: entry ? "Save" : "Add",
      fields: [
        ...(entry ? [] : [
          { name: "name", label: "Name", required: true },
          { name: "scope", label: "Scope", options: scopeOptions, value: "global" },
        ]),
        { name: "value", label: "Value", type: secret ? "password" : "textarea", value: entry?.value },
        ...(secret ? [
          { name: "domains", label: "HTTPS destinations", value: entry?.domains?.join(", "),
            note: "Separate hostnames with commas. Leave blank for ordinary Guest delivery." },
          { name: "parts", label: "Replace in", value: entry?.replace_in?.join(", "),
            note: "Use url, headers, or body. Leave blank to enable all parts for selected destinations." },
        ] : []),
      ],
      act: async form => {
        const target = entry ?? { kind, name: str(form, "name").trim(), scope: str(form, "scope") as Scope }
        const payload = { value: str(form, "value"), version: entry?.version }
        const options = { method: "PUT", revision: current.revision }
        if (secret) {
          const domains = list(str(form, "domains"))
          const replaceIn = domains.length ? list(str(form, "parts")) : []
          if (replaceIn.some(part => !hostBoundParts.includes(part))) throw new Error("Choose replacement parts from url, headers, and body.")
          const result = await actions.tracked(intent => api.mutate<DeliveryResult>(entryPath(target),
            { ...payload, domains, replace_in: replaceIn }, { ...options, intent }))
          setDelivery(result.host_bound_delivery)
        } else {
          await actions.mutate(entryPath(target), payload, options)
        }
      },
    })
  }
  const change = (entry: Entry, move: boolean) => {
    const current = catalog.data
    if (!current) return
    const scope = entry.scope === "global" ? "unattached" : "global"
    actions.dialog({
      title: move ? `Move ${entry.name} to ${scopeLabel(scope).toLowerCase()}` : `Remove ${entry.name}`,
      description: move ? "Explicit bindings on current machines follow the entry." : "New processes fail to start if their machine explicitly references this entry.",
      submit: move ? "Move" : "Remove",
      destructive: !move,
      act: async () => {
        const result = await actions.mutate<DeliveryResult>(entryPath(entry) + (move ? "/move" : ""),
          { version: entry.version, scope: move ? scope : undefined },
          { method: move ? "POST" : "DELETE", revision: current.revision })
        setDelivery(result.host_bound_delivery)
      },
    })
  }
  return <>
    <PageHeader title="Environment and secrets" icon={<LockKeyhole />}
      actions={<>
        <Button variant="secondary" disabled={!catalog.data} onClick={() => edit("env")}><Plus size={14} /> Add variable</Button>
        <Button disabled={!catalog.data} onClick={() => edit("secret")}><Plus size={14} /> Add secret</Button>
      </>} />
    <Callout error={catalog.error} />
    {delivery === "pending" && <p role="status">The catalog change was saved. Worker delivery is pending.</p>}
    {catalog.data && <Section title={`Catalog · revision ${catalog.data.revision}`}>
      {!catalog.data.items.length && <p>No variables or secrets.</p>}
      <div className="rows">{catalog.data.items.map(entry => <div className="row" key={identity(entry)}>
        <strong>{entry.name}</strong><span>{entry.kind === "secret" ? "Secret" : "Variable"} · {scopeLabel(entry.scope)}</span>
        {entry.kind === "env" && <code>{entry.value}</code>}
        {!!entry.domains?.length && <span>Host-bound · {entry.domains.join(", ")} · {entry.replace_in?.join(", ")}</span>}
        <span>Version {entry.version}</span>
        <Button variant="secondary" onClick={() => edit(entry.kind, entry)}>{entry.kind === "secret" ? "Rotate" : "Edit"}</Button>
        <Button variant="secondary" onClick={() => change(entry, true)}>Move</Button>
        <Button variant="secondary" onClick={() => change(entry, false)}>Remove</Button>
      </div>)}</div>
    </Section>}
    {!catalog.data && !catalog.error && <Skeleton className="h-24" />}
    <Section title="Machine bindings">
      <p>Running processes keep their original environment. New supported processes resolve the current settings.</p>
      <label className="field"><span>Machine</span><select value={machine} onChange={event => setMachine(event.target.value)}>
        <option value="">Select a machine</option>
        {machines?.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
      </select></label>
      {machine && <MachineBindings machine={machine} catalog={catalog.data} actions={actions} revision={revision} />}
    </Section>
  </>
}

function MachineBindings({ machine, catalog, actions, revision }: {
  machine: string; catalog?: Catalog; actions: Actions; revision: number
}) {
  const path = `machines/${segment(machine)}/environment`
  const { data, error } = useRemote<MachineEnvironment>(path, revision)
  const [delivery, setDelivery] = useState<DeliveryResult["host_bound_delivery"]>()
  if (!data) return error ? <Callout error={error} /> : <Skeleton className="h-24" />
  const save = async (bindings: Config["bindings"]) => {
    const result = await actions.mutate<DeliveryResult>(path, { env: data.configuration.env, bindings },
      { method: "PUT", revision: data.revision.machine })
    setDelivery(result.host_bound_delivery)
  }
  const bind = () => {
    if (!catalog?.items.length) return
    actions.dialog({
      title: "Bind environment entry",
      submit: "Bind",
      fields: [
        { name: "variable", label: "Variable name", required: true },
        { name: "reference", label: "Catalog entry", options: catalog.items.map(entry => ({
          value: identity(entry), label: `${entry.name} · ${scopeLabel(entry.scope)} · ${entry.kind === "secret" ? "Secret" : "Variable"}`,
        })) },
      ],
      act: async form => {
        const selected = catalog.items.find(entry => identity(entry) === str(form, "reference"))
        if (!selected) throw new Error("Select a catalog entry.")
        const { kind, name, scope } = selected
        await save({ ...data.configuration.bindings, [str(form, "variable").trim()]: { kind, name, scope } })
      },
    })
  }
  const unbind = (variable: string) => actions.dialog({
    title: `Unbind ${variable}`,
    submit: "Unbind",
    act: async () => {
      const bindings = { ...data.configuration.bindings }
      delete bindings[variable]
      await save(bindings)
    },
  })
  return <>
    <p>Machine revision {data.revision.machine} · Catalog revision {data.revision.catalog}</p>
    <Button onClick={bind} disabled={!catalog?.items.length}>Bind entry</Button>
    {delivery === "pending" && <p role="status">The binding change was saved. Worker delivery is pending.</p>}
    <div className="rows">{data.effective.map(entry => <div className="row" key={entry.variable}>
      <strong>{entry.variable}</strong><span>{entry.name} · {scopeLabel(entry.scope)}{entry.delivery === "host_bound" && " · Host-bound"}</span>
      <span>{entry.status === "missing" ? "Reference missing" : `Version ${entry.version}`}</span>
      {data.configuration.bindings?.[entry.variable] && <Button variant="secondary" onClick={() => unbind(entry.variable)}>Unbind</Button>}
    </div>)}</div>
    <MachineTrust path={path + "/host-bound-trust"} actions={actions} revision={revision} />
  </>
}

function MachineTrust({ path, actions, revision }: { path: string; actions: Actions; revision: number }) {
  const { data, error } = useRemote<Trust>(path, revision)
  if (!data) return <Callout error={error} />
  if (data.status === "not_configured") return null
  const epoch = data.execution_epoch
  const install = () => actions.dialog({
    title: "Install destination-scoped TLS trust",
    description: "Install a Worker CA in this Guest's system trust store. Applications with certificate pinning or a private trust store may require ordinary Secret delivery.",
    submit: "Install CA",
    act: () => actions.mutate(path, { install_ca: true, expected_execution_epoch: epoch },
      { revision: data.machine_revision }),
  })
  return <div className="row">
    <strong>Host-bound TLS trust</strong><State value={data.status} />
    {data.reason_code && <span>{data.reason_code}</span>}
    {data.status === "execution_required" && <span>Start the Guest to install trust for its current execution.</span>}
    {data.status === "installed" && <span>CA registered for execution {epoch}</span>}
    {data.status === "trust_required" && epoch && <Button variant="secondary" onClick={install}>Install CA</Button>}
  </div>
}
