import { useState, type FormEvent } from "react"
import { machineIngress, machineIngressPath, type DomainPlan, type MachineIngress, type IngressSettings, type RawProtocol } from "../../../../sdk/typescript/src/machine-ingress"
import { api, Callout, label, State, time } from "../../common"
import { Button } from "../../daytona/button"
import type { Actions } from "../../main"
import { pageHref } from "../../routes"

type DomainProps = {
  machineID: string; state: MachineIngress; actions: Actions; openDomain: (host: string) => Promise<void>
}

export function IngressControls({ machineID, state, actions, refresh, openDomain }: DomainProps & { refresh: () => void }) {
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const [rawPort, setRawPort] = useState("")
  const [rawMode, setRawMode] = useState("tcp")
  const path = machineIngressPath(machineID)
  const change = async (action: () => Promise<unknown>) => {
    setBusy(true)
    setError(undefined)
    try {
      await action()
      refresh()
    } catch (cause) {
      setError(cause)
    } finally {
      setBusy(false)
    }
  }
  const submitSettings = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const form = new FormData(event.currentTarget)
    const mode = form.get("mode") as IngressSettings["https_mode"]
    const configured = mode === "manual" ? Number(form.get("port")) : 0
    if (mode === "manual" && (!Number.isInteger(configured) || configured < 1 || configured > 65535)) {
      setError(new Error("Enter a Guest port between 1 and 65535."))
      return
    }
    const body: Partial<Omit<IngressSettings, "revision">> = {
      https_mode: mode, https_port: configured,
      https_protocol: mode === "manual" ? form.get("protocol") as IngressSettings["https_protocol"] : "",
      ssh_enabled: form.get("ssh") === "on",
    }
    if (state.bot_protection_available || form.get("bot") === "off") {
      body.bot_protection = form.get("bot") as IngressSettings["bot_protection"]
    }
    void change(() => actions.mutate(path + "/settings", body, { method: "PUT", revision: state.settings.revision }))
  }
  const submitRaw = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const port = Number(rawPort)
    const existing = state.raw_ports.find(item => item.guest_port === port)
    void change(() => actions.mutate(path + "/raw/" + port, { protocols: rawMode.split(",") as RawProtocol[] },
      { method: "PUT", revision: existing?.revision }))
  }
  return <>
    <Callout error={error} />
    <form key={state.settings.revision} className="actions" onSubmit={submitSettings}>
      <label>HTTPS mode <select name="mode" defaultValue={state.settings.https_mode}>
        <option value="auto">Auto</option><option value="manual">Manual</option>
      </select></label>
      <label>Guest port <input name="port" type="number" min="1" max="65535" defaultValue={state.settings.https_port || ""} /></label>
      <label>Upstream <select name="protocol" defaultValue={state.settings.https_protocol}>
        <option value="">Choose by port</option><option value="http">HTTP</option><option value="https">HTTPS</option>
      </select></label>
      <label>SSH ingress <select name="ssh" defaultValue={state.settings.ssh_enabled ? "on" : "off"}>
        <option value="on">On</option><option value="off">Off</option>
      </select></label>
      <label>Browser check <select name="bot" defaultValue={state.settings.bot_protection}>
        <option value="off">Off</option><option value="sleep_only" disabled={!state.bot_protection_available}>Sleep only</option>
        <option value="on" disabled={!state.bot_protection_available}>On</option>
      </select></label>
      <Button type="submit" size="sm" variant="outline" disabled={busy}>Save settings</Button>
    </form>
    {!state.bot_protection_available && <p className="subtle">Browser check is unavailable on this gateway.</p>}
    <div className="actions">
      <span>Upstream {label(state.default_https.upstream_readiness)}</span>
      {state.default_https.probe?.observed_port && <span>Guest port {state.default_https.probe.observed_port}</span>}
      {state.default_https.probe?.probe_error && <span>{state.default_https.probe.probe_error}</span>}
      <Button type="button" size="sm" variant="outline" onClick={refresh}>Refresh ingress status</Button>
    </div>
    <section aria-label="Raw ports">
      <h3>Raw ports</h3>
      {state.raw_ports.map(item => <div key={item.mapping_id} className="actions">
        <code>{item.public_endpoint} → {item.guest_port}</code>
        {item.protocols.map(protocol => {
          const observed = item.state[protocol]
          return <span key={protocol}>{protocol.toUpperCase()} {label(observed?.listener ?? "unknown")} · {label(observed?.upstream ?? "unobserved")}
            {observed?.last_error && <> · <code>{observed.last_error}</code></>}</span>
        })}
        <Button type="button" size="sm" variant="outline" disabled={busy || !state.raw_available} onClick={() => {
          setRawPort(String(item.guest_port))
          setRawMode(item.protocols.join(","))
        }}>Edit</Button>
        <Button type="button" size="sm" variant="outline" disabled={busy}
          onClick={() => void change(() => actions.mutate(path + "/raw/" + item.guest_port, {},
            { method: "DELETE", revision: item.revision }))}>Remove</Button>
      </div>)}
      {state.raw_available ? <form className="actions" onSubmit={submitRaw}>
        <label>Guest port <input type="number" min="1" max="65535" required value={rawPort} onChange={event => setRawPort(event.target.value)} /></label>
        <label>Protocols <select value={rawMode} onChange={event => setRawMode(event.target.value)}>
          <option value="tcp">TCP</option><option value="udp">UDP</option><option value="tcp,udp">TCP and UDP</option>
        </select></label>
        <Button type="submit" size="sm" variant="outline" disabled={busy}>Publish raw port</Button>
      </form> : <p className="subtle">Raw publishing is unavailable on this gateway.</p>}
    </section>
    <section aria-label="Custom HTTPS domains">
      <div className="actions"><h3>Custom HTTPS domains</h3><a href={pageHref("domains", machineID)}>View service domains</a></div>
      <DomainControls machineID={machineID} state={state} actions={actions} openDomain={openDomain} />
    </section>
  </>
}

export function DomainControls({ machineID, state, actions, openDomain }: DomainProps) {
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const [plan, setPlan] = useState<DomainPlan>()
  const path = machineIngressPath(machineID) + "/domains/"
  const change = async (action: () => Promise<unknown>) => {
    setBusy(true)
    setError(undefined)
    try {
      await action()
    } catch (cause) {
      setError(cause)
    } finally {
      setBusy(false)
    }
  }
  const submitPlan = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const hostname = String(new FormData(event.currentTarget).get("hostname") ?? "").trim()
    setPlan(undefined)
    void change(async () => setPlan(await machineIngress(api, machineID).domains.plan(hostname)))
  }

  return <>
    <Callout error={error} />
    {!state.domains.length && <p className="empty">No custom domains are bound to this machine.</p>}
    <div className="rows">{state.domains.map(item => <div key={item.domain_id} className="row">
      <code>{item.host}</code><State value={item.state} />
      {item.error_stage && <span>{label(item.error_stage)}</span>}
      {item.reason && <code>{item.reason}</code>}
      {item.renewal_status && <span>Renewal {label(item.renewal_status)}</span>}
      {item.checked_at && <span>Checked <time dateTime={item.checked_at}>{time(item.checked_at)}</time></span>}
      {item.expires_at && <span>Expires <time dateTime={item.expires_at}>{time(item.expires_at)}</time></span>}
      {item.dns_records.length > 0 && <details className="disclosure"><summary>DNS records</summary>
        <ul>{item.dns_records.map(record => <li key={record.name}><code>{record.name} {record.type} {record.value}</code></li>)}</ul>
      </details>}
      {item.state === "active" && <Button type="button" size="sm" variant="outline" disabled={busy}
        onClick={() => void change(() => openDomain(item.host))}>Open preview ↗</Button>}
      <Button type="button" size="sm" variant="outline" disabled={busy} onClick={() => actions.dialog({
        title: "Unbind domain", description: item.host, submit: "Unbind", destructive: true,
        act: () => actions.mutate(path + encodeURIComponent(item.host), {}, { method: "DELETE", revision: item.revision }),
      })}>Unbind</Button>
    </div>)}</div>
    {state.domains_available ? <form className="actions" onSubmit={submitPlan}>
      <label>Hostname <input name="hostname" placeholder="app.example.com" required disabled={busy} onChange={() => setPlan(undefined)} /></label>
      <Button type="submit" size="sm" variant="outline" disabled={busy}>Plan DNS</Button>
    </form> : <p className="subtle">Custom domain issuing is unavailable on this gateway.</p>}
    {plan && <div>
      <p>Certificate issuer · {plan.issuance === "acme" ? "ACME" : "Local CA"}</p>
      <ul>{plan.dns_records.map(record => <li key={record.name}><code>{record.name} {record.type} {record.value}</code></li>)}</ul>
      <Button type="button" size="sm" variant="outline" disabled={busy} onClick={() => void change(async () => {
        await actions.mutate(path + encodeURIComponent(plan.host), { confirm: true }, { method: "PUT" })
        setPlan(undefined)
      })}>Confirm {plan.host}</Button>
    </div>}
  </>
}
