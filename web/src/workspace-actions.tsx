import { useEffect, useRef, useState } from "react"
import type { FormEvent } from "react"
import {
  Cable,
  Check,
  AppWindow,
  Box,
  CodeXml,
  ExternalLink,
  Feather,
  Smartphone,
  Copy,
  Ellipsis,
  GitFork,
  Monitor,
  Moon,
  Play,
  Power,
  SquareTerminal,
  Waypoints,
  Trash2,
  Zap,
} from "lucide-react"
import { operation, terminalStates } from "../../sdk/typescript/src/index"
import type { Capability, Machine, MemoryForkBackend, Operation, Service } from "../../sdk/typescript/src/index"
import type { Actions } from "./main"
import { bundleBound, Callout, fullStateBlock, label, machinePowerState, segment, State, str, useRemote } from "./common"
import type { Field } from "./common"
import { forkMemorySupport, memoryForkBackendLabel } from "./memory-fork"
import { Button } from "./daytona/button"
import { Modal } from "./ui"
import { desktopHref, machineHref, terminalHref } from "./routes"
import { fixtureScene, useCollection } from "./api"
import consoleStyles from "./features/console/console.module.css"
import { MachineWebAddress } from "./features/machine/MachineWebAddress"
import { PreviewQR } from "./features/console/PreviewQR"
import {
  DropdownMenu,
  DropdownMenuTrigger,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
} from "./daytona/dropdown-menu"

const forkCountPresets = [1, 5, 10, 20]

export function powerDialog(m: Machine, actions: Actions, kind: string) {
  const deleting = kind === "delete"
  const managed = bundleBound(m)
  const captures = kind === "pause" || kind === "hibernate"
  actions.dialog({
    title: (kind === "stop" ? "Cold stop" : kind === "pause" ? "Hibernate" : label(kind)) + " machine",
    submit: captures ? "Hibernate" : label(kind),
    description:
      captures
        ? "Save the complete running state, including memory, for a later resume."
        : kind === "standby"
          ? "Suspend the execution in memory. The host keeps its current allocation."
        : kind === "stop"
          ? "This ends the running execution. The guest disk is retained."
          : deleting
            ? "Delete " + m.name + " and its runtime binding. Active dependencies can block deletion."
            : undefined,
    destructive: deleting || kind === "stop",
    fields:
      captures
        ? [{ name: "allow_active_tasks", label: "Include active persistent tasks", type: "checkbox" }]
        : kind === "stop" && !managed
          ? [{ name: "cancel_tasks", label: "Cancel active persistent tasks first", type: "checkbox" }]
          : [],
    act: (f) =>
      actions.mutate(
        "machines/" + segment(m.machine_id) + (deleting ? "" : "/" + kind),
        {
          expected_generation: m.binding_generation,
          ...(f.has("allow_active_tasks") ? (kind === "hibernate"
            ? { activity_policy: { allow_active_tasks: true } } : { allow_active_tasks: true }) : {}),
          ...(f.has("cancel_tasks") ? { cancel_tasks: true } : {}),
        },
        { method: deleting ? "DELETE" : "POST", revision: m.revision },
      ),
  })
}

function forkMemoryField(capability?: Capability): Field {
  const { available, observation, native, kernelCow } = forkMemorySupport(capability)
  const autoAvailable = native || kernelCow
  let note = capability?.message || capability?.reason_code || "Fork has not been verified for this source."
  if (available) {
    if (kernelCow) note = "Auto automatically uses Kernel CoW on this Worker."
    else if (native) note = "Auto uses Native memory fork on this host kernel."
    else note = observation?.unavailable_reason || "This execution has not reported a supported RAM backend."
  }
  return {
    name: "memory_fork_backend",
    label: "Memory backend",
    value: autoAvailable ? "auto" : "",
    options: [
      { value: "auto", label: "Auto (optimal)", disabled: !autoAvailable },
      { value: "kernel_cow", label: memoryForkBackendLabel("kernel_cow"), disabled: !kernelCow },
      { value: "native", label: memoryForkBackendLabel("native"), disabled: !native },
    ],
    note,
  }
}

function forkMemoryRequest(form: FormData) {
  const backend = str(form, "memory_fork_backend")
  return backend ? { memory_fork_backend: backend } : {}
}

export function copyDialog(m: Machine, actions: Actions, live: boolean, independent = false) {
  actions.dialog({
    title: independent ? "Fork machine" : live ? "Live Fork" : "Clone machine",
    submit: live ? "Create fork" : "Create clone",
    description: independent ? "Branch the running state into an independent child machine."
      : live
      ? "Branch the running execution. Parent and child continue from the same point."
      : "Clone the stopped disk into a fresh standalone machine.",
    fields: [
      {
        name: "child_name",
        label: "Child machine name",
        value: m.name + (live ? "-fork" : "-clone"),
        required: true,
      },
      ...(independent ? [forkMemoryField(m.capabilities?.["state.independent_fork"])] : []),
    ],
    act: (f) =>
      actions.mutate(
        "machines/" + segment(m.machine_id) + (live ? "/forks" : "/clones"),
        {
          child_name: str(f, "child_name"),
          expected_generation: m.binding_generation,
          ...(live ? {} : { copy_policy: "managed_clean" }),
          ...(independent ? { require_independent: true, ...forkMemoryRequest(f) } : {}),
        },
        { revision: m.revision },
      ),
  })
}

export function forkBatchDialog(m: Machine, actions: Actions) {
  const managedAvailable = !fixtureScene && machinePowerState(m) === "running"
  actions.dialog({
    title: "Fork machines",
    description: "Create independent children from one source capture." +
      (!fixtureScene && !managedAvailable ? " Managed Fork options require a running source." : ""),
    submit: "Fork batch",
    fields: [{ name: "children", label: "Child names, one per line", type: "textarea", required: true },
      forkMemoryField(m.capabilities?.["state.fork_batch"]),
      ...(managedAvailable ? [
        { name: "managed_agent_sessions", label: "Record Agent sessions for adoption", type: "checkbox" as const },
        { name: "managed_automations", label: "Copy Automation jobs in the paused state", type: "checkbox" as const },
      ] : []),
      { name: "best_effort", label: "Create as many children as the Worker can admit", type: "checkbox" }],
    act: (f) => actions.mutate("machines/" + segment(m.machine_id) + "/fork-batches", {
      expected_generation: m.binding_generation,
      require_independent: true,
      ...forkMemoryRequest(f),
      ...(managedAvailable && f.has("managed_agent_sessions") ? { managed_agent_sessions: true } : {}),
      ...(managedAvailable && f.has("managed_automations") ? { managed_automations: true } : {}),
      ...(f.has("best_effort") ? { admission: "best_effort" } : {}),
      children: str(f, "children").split("\n").map(name => name.trim()).filter(Boolean).map(name => ({ name })),
    }, { revision: m.revision }),
  })
}

export function canForkMachine(m: Machine) {
  const power = machinePowerState(m)
  const deep = bundleBound(m)
  const canCapture = power === "running" || power === "standby"
  if (canCapture) {
    if (deep) {
      return fullStateBlock(m, "state.independent_fork") === undefined ||
        fullStateBlock(m, "state.fork_batch") === undefined ||
        m.capabilities?.live_fork?.supported === true
    }
    return m.capabilities?.live_fork?.supported !== false
  }
  if (power === "stopped" && !deep) {
    return m.capabilities?.independent_clone?.supported !== false
  }
  return false
}

export function ForkMachineDialog({ machine: m, actions, open, onOpenChange, initialCount = 1 }: {
  machine: Machine
  actions: Actions
  open: boolean
  onOpenChange: (open: boolean) => void
  initialCount?: number
}) {
  const power = machinePowerState(m)
  const deep = bundleBound(m)
  const canCapture = power === "running" || power === "standby"
  const stoppedClone = !canCapture && power === "stopped" && !deep
  const independentCap = m.capabilities?.["state.independent_fork"]
  const batchCap = m.capabilities?.["state.fork_batch"]
  const supportsIndependent = deep && fullStateBlock(m, "state.independent_fork") === undefined
  const supportsBatch = deep && fullStateBlock(m, "state.fork_batch") === undefined
  const memCap = supportsBatch ? batchCap : independentCap
  const memSupport = forkMemorySupport(memCap)
  const autoAvailable = memSupport.native || memSupport.kernelCow

  const [count, setCount] = useState(initialCount)
  const [baseName, setBaseName] = useState(() => m.name + (stoppedClone ? "-clone" : "-fork"))
  const [customNames, setCustomNames] = useState(false)
  const [namesText, setNamesText] = useState("")
  const [backend, setBackend] = useState<MemoryForkBackend | "">("auto")
  const [managedAgents, setManagedAgents] = useState(false)
  const [managedAutomations, setManagedAutomations] = useState(false)
  const [bestEffort, setBestEffort] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>()
  const [receipt, setReceipt] = useState<Operation>()
  const [poll, setPoll] = useState(0)

  const opId = receipt?.operation_id
  const observed = useRemote<Operation>(opId ? operation(opId) : "", poll)
  const current = observed.data ?? receipt
  const activeOp = Boolean(current && !terminalStates.has(current.state))

  useEffect(() => {
    if (!open) {
      setReceipt(undefined)
      setError(undefined)
      setBusy(false)
      setCount(initialCount)
      setBaseName(m.name + (stoppedClone ? "-clone" : "-fork"))
      setCustomNames(false)
      setNamesText("")
      setBackend("auto")
    }
  }, [open, m.machine_id, m.name, initialCount, stoppedClone])

  useEffect(() => {
    if (!activeOp || !open) return
    const timer = setInterval(() => setPoll(value => value + 1), 600)
    return () => clearInterval(timer)
  }, [activeOp, open])

  const effectiveCount = supportsBatch && !stoppedClone ? Math.max(1, Math.min(20, count)) : 1
  const generatedNames = effectiveCount === 1
    ? [baseName.trim()]
    : Array.from({ length: effectiveCount }, (_, i) => `${baseName.trim()}-${i + 1}`)
  const targetNames = customNames && effectiveCount > 1
    ? namesText.split("\n").map(line => line.trim()).filter(Boolean)
    : generatedNames.filter(Boolean)
  const batchMode = supportsBatch && !stoppedClone && (targetNames.length > 1 || (customNames && targetNames.length > 0))
  const canSubmit = targetNames.length > 0 && new Set(targetNames).size === targetNames.length && (canCapture || stoppedClone)

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy || !canSubmit) return
    setBusy(true)
    setError(undefined)
    try {
      const chosenBackend = backend === "auto"
        ? (autoAvailable ? "auto" : undefined)
        : backend || undefined
      let op: Operation
      if (stoppedClone) {
        op = await actions.mutate<Operation>("machines/" + segment(m.machine_id) + "/clones", {
          child_name: targetNames[0],
          expected_generation: m.binding_generation,
          copy_policy: "managed_clean",
        }, { revision: m.revision })
      } else if (batchMode) {
        op = await actions.mutate<Operation>("machines/" + segment(m.machine_id) + "/fork-batches", {
          expected_generation: m.binding_generation,
          require_independent: true,
          ...(chosenBackend ? { memory_fork_backend: chosenBackend } : {}),
          ...(power === "running" && managedAgents ? { managed_agent_sessions: true } : {}),
          ...(power === "running" && managedAutomations ? { managed_automations: true } : {}),
          ...(bestEffort ? { admission: "best_effort" } : {}),
          children: targetNames.map(name => ({ name })),
        }, { revision: m.revision })
      } else {
        op = await actions.mutate<Operation>("machines/" + segment(m.machine_id) + "/forks", {
          child_name: targetNames[0],
          expected_generation: m.binding_generation,
          ...(supportsIndependent ? { require_independent: true, ...(chosenBackend ? { memory_fork_backend: chosenBackend } : {}) } : {}),
        }, { revision: m.revision })
      }
      setReceipt(op)
    } catch (err) {
      setError(err)
    } finally {
      setBusy(false)
    }
  }

  const readyChildren = current?.children?.filter(child => child.state === "ready").length ?? 0
  const totalChildren = current?.children?.length ?? targetNames.length
  const selectedBackend = typeof current?.result?.selected_memory_fork_backend === "string"
    ? current.result.selected_memory_fork_backend : undefined

  return <Modal open={open} onOpenChange={next => { if (!busy) onOpenChange(next) }} busy={busy} size="md"
    title={stoppedClone ? `Clone ${m.name}` : `Fork ${m.name}`}
    description={stoppedClone
      ? "Source is stopped. Cloning copies the retained disk and cold-starts a fresh machine."
      : "Branch the live memory and disk state into independent machine(s). The optimal memory engine is selected automatically."}
    footer={current ? <Button variant="secondary" onClick={() => onOpenChange(false)}>Done</Button> : <>
      <Button variant="ghost" onClick={() => onOpenChange(false)} disabled={busy}>Cancel</Button>
      <Button variant="default" type="submit" form="unified-fork-form" disabled={busy || !canSubmit}>
        {busy ? "Forking…" : stoppedClone ? "Create clone" : targetNames.length > 1 ? `Fork ${targetNames.length} machines` : "Create fork"}
      </Button>
    </>}>
    {current ? <div className="stack" role="status">
      <div className="row">
        <State value={current.state} />
        <strong>{label(current.stage)}</strong>
        {selectedBackend && <span>Engine: <code>{memoryForkBackendLabel(selectedBackend as MemoryForkBackend)}</code></span>}
      </div>
      {Boolean(current.children?.length) && <>
        <p>{readyChildren} / {totalChildren} forked machines ready</p>
        <div className="rows">
          {current.children?.map(child => <div className="row" key={child.ordinal}>
            {child.state === "ready"
              ? <a href={machineHref(child.machine_id)} onClick={() => onOpenChange(false)}>{child.machine_id}</a>
              : <code>{child.machine_id}</code>}
            <State value={child.state} />
            {child.error_code && <code>{child.error_code}</code>}
          </div>)}
        </div>
      </>}
      <Callout error={observed.error} />
      {current.error && <div className="callout" role="alert"><strong>{current.error.code}</strong><span>{current.error.message}</span></div>}
      <div className="actions">
        <a href={"#/operations/" + segment(current.operation_id)} onClick={() => onOpenChange(false)}>View operation</a>
        {!current.children?.length && current.state === "succeeded" && typeof current.result?.child_machine_id === "string" &&
          <a href={machineHref(current.result.child_machine_id)} onClick={() => onOpenChange(false)}>Open forked machine</a>}
      </div>
    </div> : <form id="unified-fork-form" className="stack" onSubmit={submit}>
      {supportsBatch && !stoppedClone && <div className="field">
        <span>Count</span>
        <div className="actions">
          {forkCountPresets.map(preset => (
            <Button key={preset} size="sm" variant={effectiveCount === preset && !customNames ? "default" : "outline"}
              onClick={() => { setCustomNames(false); setCount(preset) }}>
              {preset === 1 ? "1 machine" : `${preset} machines`}
            </Button>
          ))}
          <input type="number" min={1} max={20} aria-label="Fork count" style={{ width: 72 }}
            value={effectiveCount} onChange={event => { setCustomNames(false); setCount(Number(event.target.value) || 1) }} />
        </div>
      </div>}

      {!customNames ? <label className="field">
        <span>{effectiveCount > 1 ? "Name prefix" : "New machine name"}</span>
        <input autoFocus value={baseName} required disabled={busy}
          onChange={event => setBaseName(event.target.value)} placeholder={m.name + "-fork"} />
        {effectiveCount > 1 && <small>Creates {baseName.trim() || "fork"}-1 … {baseName.trim() || "fork"}-{effectiveCount}</small>}
      </label> : <label className="field">
        <span>Child names (one per line, max 20)</span>
        <textarea rows={4} value={namesText} required disabled={busy}
          onChange={event => setNamesText(event.target.value)} placeholder={`${m.name}-1\n${m.name}-2`} />
      </label>}

      {supportsBatch && !stoppedClone && effectiveCount > 1 && (
        <label className="row" style={{ gap: 8 }}>
          <input type="checkbox" checked={customNames} onChange={event => {
            const next = event.target.checked
            setCustomNames(next)
            if (next && !namesText.trim()) setNamesText(generatedNames.join("\n"))
          }} />
          <span>Customize individual child names</span>
        </label>
      )}

      {deep && canCapture && <details className="disclosure">
        <summary>Advanced options</summary>
        <div className="stack" style={{ paddingTop: 8 }}>
          <label className="field">
            <span>Memory backend</span>
            <select aria-label="Memory backend" value={backend} onChange={event => setBackend(event.target.value as MemoryForkBackend | "")}>
              <option value="auto" disabled={!autoAvailable}>Auto ({memSupport.kernelCow ? "Kernel CoW" : "Native"})</option>
              <option value="kernel_cow" disabled={!memSupport.kernelCow}>{memoryForkBackendLabel("kernel_cow")}</option>
              <option value="native" disabled={!memSupport.native}>{memoryForkBackendLabel("native")}</option>
            </select>
            <small>{memSupport.kernelCow ? "Kernel CoW is available and selected automatically." : "Uses Native layered CoW on this host kernel."}</small>
          </label>
          {supportsBatch && power === "running" && <>
            <label className="row" style={{ gap: 8 }}><input type="checkbox" checked={managedAgents} onChange={event => setManagedAgents(event.target.checked)} /><span>Record Agent sessions for adoption</span></label>
            <label className="row" style={{ gap: 8 }}><input type="checkbox" checked={managedAutomations} onChange={event => setManagedAutomations(event.target.checked)} /><span>Copy Automation jobs in paused state</span></label>
          </>}
          {supportsBatch && effectiveCount > 1 && (
            <label className="row" style={{ gap: 8 }}><input type="checkbox" checked={bestEffort} onChange={event => setBestEffort(event.target.checked)} /><span>Best-effort admission (create as many as fit)</span></label>
          )}
        </div>
      </details>}
      <Callout error={error} />
    </form>}
  </Modal>
}

export function hasManagedSSH(machine: Machine) {
  const access = machine.capabilities?.["access.managed_ssh"]
  return access?.status === "supported" && access.supported === true && access.constraints?.manage_allowed === true &&
    access.constraints.path === "configured"
}

export function hasVerifiedSSHHostKey(machine: Machine) {
  const evidence = machine.binding?.guest_management_evidence
  return evidence?.ssh_ready === true && Boolean(evidence.ssh_host_key?.trim())
}

function ConnectionInfo({ machine, actions }: { machine: Machine; actions: Actions }) {
  const { items, error } = useCollection<Service>("machines/" + segment(machine.machine_id) + "/services", machine.revision)
  const [copiedCommand, setCopiedCommand] = useState(""),
    [copyError, setError] = useState<unknown>()
  const service = items?.find((item) => item.protocol === "ssh" && item.enabled !== false)
  const cmd = "sandboxctl ssh-config " + machine.machine_id
  const hostKey = "sandboxctl ssh-host-key " + machine.machine_id
  const managed = hasManagedSSH(machine)
  const direct = hasVerifiedSSHHostKey(machine)
  const manual = hostKey + "\n" + cmd + "\nssh sandbox-" + machine.machine_id
  let commands = fixtureScene === "30" ? cmd : manual
  if (managed) commands = "sandboxctl ssh " + machine.machine_id
  else if (direct) commands = "sandboxctl ssh --legacy " + machine.machine_id
  const copied = commands === copiedCommand
  return <><section aria-label="SSH with sandboxctl">
    <div className={consoleStyles.connectionLabel}><h3>CLI</h3><span>Connect using OpenSSH</span></div>
    <Callout error={error || copyError} />
    {managed || service ? <>
      <div className={consoleStyles.commands}>
        <pre>{fixtureScene === "30" ? "$ " + commands : commands}</pre>
        <Button size="sm" variant="outline" className={consoleStyles.copyCommand} aria-label={copied ? "SSH commands copied" : "Copy SSH commands"}
          onClick={() => navigator.clipboard.writeText(commands).then(() => setCopiedCommand(commands)).catch(setError)}>
          {copied ? <><Check /> Copied</> : <><Copy /> Copy</>}
        </Button>
      </div>
      {managed ? <p className={consoleStyles.sshHint}>Managed SSH is configured. When you connect, the platform checks your permission to manage this machine and authorizes your SSH public key for this session.
        {machine.capabilities?.["access.managed_ssh"]?.constraints?.host_key_status === "observed" && " The platform has observed the host key for this execution."}
        {" "}After CLI login, OpenSSH and editors can use the generated <code>NAME.sandbox</code> alias for a unique eligible name.</p>
        : direct && <p className={consoleStyles.sshHint}>Use a public key authorized for your Guest SSH user.</p>}
      {service && (managed || direct) ? <details className={consoleStyles.sshHint}><summary>Manual OpenSSH setup</summary>
        <p>With an enrolled key, use <code>sandboxctl ssh --legacy {machine.machine_id}</code> or select one with <code>--identity FILE</code>.</p>
        <p>Add the output of <code>{hostKey}</code> to <code>~/.ssh/sandbox_known_hosts</code> and the output of <code>{cmd}</code> to your SSH configuration. Then run <code>ssh sandbox-{machine.machine_id}</code>.</p>
      </details> : !managed && !fixtureScene && <p className={consoleStyles.sshHint}>Add the verified host key to <code>~/.ssh/sandbox_known_hosts</code> and the generated Host entry to your SSH configuration.</p>}
    </> : !items && !error ? <p role="status">Checking published services…</p> : items ? <p className={consoleStyles.sshHint}><a href={"#/machines/" + segment(machine.machine_id) + "/networking"}>Publish an SSH service</a> for guest port 22 to connect.</p> : null}
  </section>
    <MachineWebAddress machine={machine} services={items} servicesError={error} actions={actions} revision={machine.revision} /></>
}

function useTerminalLaunch(machine: Machine, actions: Actions, onOpened?: () => void) {
  const [opening, setOpening] = useState(false)
  const pending = useRef(false)
  const [error, setError] = useState<unknown>()
  async function openTerminal() {
    if (pending.current) return
    pending.current = true
    setOpening(true)
    setError(undefined)
    try {
      const session = await actions.mutate<{ exec_id: string }>("machines/" + segment(machine.machine_id) + "/execs", {
        argv: ["/bin/sh"], cwd: machine.boot_mode === "system" && bundleBound(machine) ? "/" : "/workspace",
        user: "root", tty: true, interactive: true, cols: 100, rows: 28,
      }, { revision: machine.revision })
      if (!session?.exec_id) throw new Error("The terminal response did not include a session.")
      onOpened?.()
      location.hash = terminalHref(machine.machine_id, session.exec_id)
    } catch (error) {
      setError(error)
    } finally {
      pending.current = false
      setOpening(false)
    }
  }
  return { opening, error, openTerminal }
}

export function ConnectDialog({ machine, actions, open, onOpenChange }: {
  machine: Machine; actions: Actions; open: boolean; onOpenChange: (open: boolean) => void
}) {
  const { opening, error, openTerminal } = useTerminalLaunch(machine, actions, () => onOpenChange(false))
  const desktop = (machine.desktop_profile === "software-vnc-v1" || machine.desktop_profile === "computer-use-v1")
  return <Modal open={open} onOpenChange={onOpenChange} busy={opening} size="md" className={consoleStyles.connectDialog}
    title={`Open ${machine.name}`} description="Pick how you want to get into this machine.">
    <div className={consoleStyles.connectBody}>
      <ConnectionInfo machine={machine} actions={actions} />
      <section aria-label="Web">
      <div className={consoleStyles.connectionLabel}><h3>Web</h3></div>
      <div className={consoleStyles.connectionLinks}>
        <Button className={consoleStyles.connectionLink} variant="outline" onClick={() => void openTerminal()} disabled={opening}>
          <i><SquareTerminal size={18}/></i><span><strong>{opening ? "Opening…" : "Web terminal"}</strong><small>Interactive guest shell</small></span>
        </Button>
        {desktop && <Button className={consoleStyles.connectionLink} variant="outline" asChild>
          <a href={desktopHref(machine.machine_id)} onClick={event => {
            if (opening) { event.preventDefault(); return }
            onOpenChange(false)
          }} aria-disabled={opening || undefined}>
            <i><Monitor size={18}/></i><span><strong>Desktop</strong><small>Guest display via VNC</small></span>
          </a>
        </Button>}
      </div>
      <Callout error={error} />
      </section>
      {fixtureScene === "30" ? <ConnectionPreview /> : <>
        <LiveEditorAndMobileGuide machine={machine} />
        <a className={consoleStyles.sessionsLink} href={machineHref(machine.machine_id, "terminal")} onClick={event => {
          if (opening) { event.preventDefault(); return }
          onOpenChange(false)
        }}><Waypoints size={15} /> Browse existing sessions</a>
      </>}
    </div>
  </Modal>
}

function LiveEditorAndMobileGuide({ machine }: { machine: Machine }) {
  const [copiedTarget, setCopiedTarget] = useState("")
  const managed = hasManagedSSH(machine)
  const hostAlias = managed ? `${machine.name}.sandbox` : `sandbox-${machine.machine_id}`
  const sshCmd = managed ? `sandboxctl ssh ${machine.machine_id}` : `ssh ${hostAlias}`
  const editors = [
    { name: "VS Code", icon: CodeXml, cmd: `code --remote ssh-remote+${hostAlias} /` },
    { name: "Cursor", icon: Box, cmd: `cursor --remote ssh-remote+${hostAlias} /` },
    { name: "Antigravity", icon: AppWindow, cmd: `ssh ${hostAlias}` },
    { name: "Zed", icon: Feather, cmd: `zed ssh://${hostAlias}/` },
  ]
  const copy = (labelKey: string, text: string) => {
    void navigator.clipboard.writeText(text).then(() => setCopiedTarget(labelKey)).catch(() => {})
  }
  return <>
    <section aria-label="Editors">
      <div className={consoleStyles.connectionLabel}><h3>Editors</h3><span>Click to copy Remote-SSH launch command</span></div>
      <div className={consoleStyles.editors}>{editors.map(({ name, icon: Icon, cmd }) => (
        <button type="button" className={consoleStyles.editor} key={name} title={cmd}
          onClick={() => copy(name, cmd)}>
          <i><Icon size={18} /></i>
          <span>{copiedTarget === name ? "Copied!" : name}</span>
        </button>
      ))}</div>
    </section>
    <section aria-label="Mobile SSH">
      <div className={consoleStyles.connectionLabel}><h3>Mobile SSH</h3><span>Termius / Blink / iSH</span></div>
      <div className={consoleStyles.commands}>
        <pre>{sshCmd}</pre>
        <Button size="sm" variant="outline" className={consoleStyles.copyCommand}
          onClick={() => copy("mobile", sshCmd)}>
          {copiedTarget === "mobile" ? <><Check /> Copied</> : <><Smartphone size={14} /> Copy</>}
        </Button>
      </div>
    </section>
  </>
}

function ConnectionPreview() {
  const editors = [
    { name: "VS Code", icon: CodeXml },
    { name: "Cursor", icon: Box },
    { name: "Antigravity", icon: AppWindow },
    { name: "Zed", icon: Feather },
  ]
  return <>
    <section aria-label="Editors">
      <div className={consoleStyles.connectionLabel}><h3>Editors</h3><span>SSH setup preview</span></div>
      <div className={consoleStyles.editors}>{editors.map(({ name, icon: Icon }) =>
        <div className={consoleStyles.editor} key={name}><i><Icon size={18} /></i><span>{name}</span></div>
      )}</div>
    </section>
    <section aria-label="Mobile">
      <div className={consoleStyles.connectionLabel}><h3>Mobile</h3></div>
      <div className={consoleStyles.phoneCard}>
        <div className={consoleStyles.qr}><PreviewQR /></div>
        <div><strong>Scan with your phone</strong>
          <p>This example QR code displays a preview message.</p>
          <span>Connection details and tokens</span>
        </div>
      </div>
    </section>
  </>
}

export function WorkspaceActions({
  machine: m,
  actions,
  compact = false,
  surface,
  capture,
  captureBlock,
}: {
  machine: Machine
  actions: Actions
  compact?: boolean
  surface?: "row" | "detail"
  capture?: () => void
  captureBlock?: string
}) {
  const quickTerminal = useTerminalLaunch(m, actions)
  const [connect, setConnect] = useState(fixtureScene === "30" && surface === "detail")
  const [forkOpen, setForkOpen] = useState(false)
  const connectButton = useRef<HTMLButtonElement>(null)
  const changeConnect = (open: boolean) => {
    setConnect(open)
    if (!open) requestAnimationFrame(() => connectButton.current?.focus())
  }
  const power = machinePowerState(m)
  const deep = bundleBound(m)
  const running = power === "running",
    paused = !deep && (power === "hibernated" || m.observed_state === "paused" && m.availability !== "unknown"),
    cold = ["created", "stopped"].includes(power)
  const canCapture = running || power === "standby"
  const forkable = canForkMachine(m)
  const forkLabel = !canCapture && power === "stopped" && !deep ? "Clone" : "Fork"
  const nativePowerActions = [
    { key: "lifecycle.standby", name: "Standby", icon: Moon, available: running, act: () => powerDialog(m, actions, "standby") },
    { key: "state.hibernate", name: "Hibernate", icon: Moon, available: canCapture, act: () => powerDialog(m, actions, "hibernate") },
  ]
  return (
    <div className={consoleStyles.workspaceActions} data-surface={surface}>
      <Button className={consoleStyles.openButton} ref={connectButton} variant={compact && !surface ? "ghost" : "default"} size={compact && !surface ? "icon-sm" : "sm"}
        aria-label={"Open " + m.name} onClick={() => changeConnect(true)}>
        <ExternalLink />{(!compact || surface) && "Open"}
      </Button>
      {surface === "detail" && <div className={consoleStyles.powerActions}>
        <Button variant="outline" size="sm" disabled={!forkable} onClick={() => setForkOpen(true)}><GitFork size={13} />{forkLabel}</Button>
        <Button variant="outline" size="sm" disabled={Boolean(captureBlock)} title={captureBlock} onClick={capture}>Snapshot</Button>
        {cold && <Button variant="outline" size="sm" onClick={() => powerDialog(m, actions, "start")}>Start</Button>}
        {running && deep && nativePowerActions.map(({ key, name, available, act }) => {
          const reason = fullStateBlock(m, key)
          return <Button key={key} variant="outline" size="sm" disabled={!available || Boolean(reason)} title={reason} onClick={act}>{name}</Button>
        })}
        {running && !deep && <Button variant="outline" size="sm" disabled={m.capabilities?.pause?.supported === false}
          onClick={() => powerDialog(m, actions, "pause")}>Hibernate</Button>}
        {running && <Button variant="outline" size="sm" disabled={deep && Boolean(fullStateBlock(m, "lifecycle.stop"))}
          onClick={() => powerDialog(m, actions, "stop")}>Stop</Button>}
        {(power === "standby" || power === "hibernated") && <Button variant="outline" size="sm"
          disabled={deep && power === "standby" && Boolean(fullStateBlock(m, "lifecycle.standby_wake"))}
          onClick={() => powerDialog(m, actions, paused ? "resume" : "wake")}>Wake</Button>}
      </div>}
      {surface === "detail" && <div className={consoleStyles.mobileConsoles}>
        <Button variant="outline" onClick={() => void quickTerminal.openTerminal()} disabled={quickTerminal.opening}>
          <SquareTerminal />{quickTerminal.opening ? "Opening…" : "Web terminal"}
        </Button>
        {(m.desktop_profile === "software-vnc-v1" || m.desktop_profile === "computer-use-v1") && <Button variant="outline" asChild><a href={desktopHref(m.machine_id)}><Monitor />Desktop</a></Button>}
        <Callout error={quickTerminal.error} />
      </div>}
      <ConnectDialog machine={m} actions={actions} open={connect} onOpenChange={changeConnect} />
      <ForkMachineDialog machine={m} actions={actions} open={forkOpen} onOpenChange={setForkOpen} />
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button className={surface === "detail" ? consoleStyles.extraActions : undefined} size="icon-sm" variant={compact ? "ghost" : "outline"} aria-label={"Actions for " + m.name}>
            <Ellipsis />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="min-w-48">
          <DropdownMenuItem onSelect={() => changeConnect(true)}>
            <Cable />
            Connection options
          </DropdownMenuItem>
          <DropdownMenuItem disabled={!forkable} onSelect={() => setForkOpen(true)}>
            <GitFork />
            {forkLabel}…
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          {deep && nativePowerActions.map(({ key, name, icon: Icon, available, act }) => {
            const reason = fullStateBlock(m, key)
            return <DropdownMenuItem key={key} disabled={!available || Boolean(reason)} title={reason} onSelect={act}>
              <Icon />{name}
            </DropdownMenuItem>
          })}
          {!deep && running && (
            <DropdownMenuItem disabled={m.capabilities?.pause?.supported === false} onSelect={() => powerDialog(m, actions, "pause")}>
              <Moon />
              Hibernate
            </DropdownMenuItem>
          )}
          {paused && (
            <DropdownMenuItem onSelect={() => powerDialog(m, actions, "resume")}>
              <Play />
              Resume
            </DropdownMenuItem>
          )}
          {cold && (
            <DropdownMenuItem onSelect={() => powerDialog(m, actions, "start")}>
              <Play />
              Start
            </DropdownMenuItem>
          )}
          {(power === "standby" || power === "hibernated") && <DropdownMenuItem
            disabled={deep && power === "standby" && Boolean(fullStateBlock(m, "lifecycle.standby_wake"))}
            title={deep && power === "standby" ? fullStateBlock(m, "lifecycle.standby_wake") : undefined}
            onSelect={() => powerDialog(m, actions, "wake")}>
            <Zap />Wake
          </DropdownMenuItem>}
          {running && (
            <DropdownMenuItem disabled={deep && Boolean(fullStateBlock(m, "lifecycle.stop"))} title={deep ? fullStateBlock(m, "lifecycle.stop") : undefined} onSelect={() => powerDialog(m, actions, "stop")}>
              <Power />
              Cold stop
            </DropdownMenuItem>
          )}
          <DropdownMenuSeparator />
          <DropdownMenuItem
            className="text-destructive-foreground"
            disabled={deep && (m.boot_mode !== "system" || power !== "stopped")}
            title={deep && m.boot_mode === "system" && power !== "stopped" ? "Stop the System machine before deleting it" : undefined}
            onSelect={() => powerDialog(m, actions, "delete")}
          >
            <Trash2 />
            Delete machine
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  )
}
