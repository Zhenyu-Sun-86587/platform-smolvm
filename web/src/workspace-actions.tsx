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
  RotateCw,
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
import { t } from "./i18n"
import { guestWorkspace } from "./guest-workspace"
import { friendlyText, machineCLIArg } from "./display"
import { api, fixtureScene, useCollection } from "./api"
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

function wakeAction(machine: Machine) {
  if (machinePowerState(machine) === "standby") return "wake"
  return bundleBound(machine) ? "start" : "resume"
}

async function stopMachine(machine: Machine, actions: Actions, cancelTasks: boolean) {
  const path = "machines/" + segment(machine.machine_id)
  let current = await api.getMachine(machine.machine_id)
  if (current.binding_generation !== machine.binding_generation) {
    throw new Error(t("The machine binding changed. Review the machine and try again.", "机器绑定已变更，请重新查看后再试。"))
  }
  const power = machinePowerState(current)
  const change = (action: string, extra = {}) => actions.mutate<Operation>(path + "/" + action, {
    expected_generation: current.binding_generation, ...extra,
  }, { revision: current.revision })
  async function after(operation: Operation, state: "running" | "stopped") {
    await api.waitOperationSuccess(operation.operation_id)
    const latest = await api.get<Machine>(path + "/wait?until=" + state, AbortSignal.timeout(60000))
    if (latest.binding_generation !== current.binding_generation || machinePowerState(latest) !== state) {
      throw new Error(t("The machine changed during the operation. Review its current state.", "操作期间机器已变更，请查看当前状态。"))
    }
    return latest
  }
  // A Worker can cold-stop only a running execution. Restore suspended guests first.
  if (power === "standby" || power === "hibernated") {
    current = await after(await change(wakeAction(current)), "running")
  }
  return change("stop", cancelTasks ? { cancel_tasks: true } : {})
}

export function changePower(m: Machine, actions: Actions, kind: string) {
  const path = "machines/" + segment(m.machine_id)
  const mutate = (action: string, fields = {}) => actions.mutate<Operation>(path + "/" + action,
    { expected_generation: m.binding_generation, ...fields }, { revision: m.revision })
  if (["start", "resume", "wake", "standby", "stop", "reboot"].includes(kind)) {
    actions.runPower(m.machine_id, () => kind === "stop" ? stopMachine(m, actions, false) : mutate(kind))
    return
  }
  const deleting = kind === "delete"
  const cancelTasks = kind === "stop-and-cancel"
  const needsStop = ["running", "standby", "hibernated"].includes(machinePowerState(m))
  actions.dialog({
    title: deleting ? t("Delete machine", "删除机器") : cancelTasks ? t("Stop and cancel tasks", "停止并取消任务")
      : t("Hibernate machine", "休眠机器"),
    submit: deleting && needsStop ? t("Stop & delete", "停止并删除") : deleting ? t("Delete", "删除")
      : cancelTasks ? t("Stop and cancel tasks", "停止并取消任务") : t("Hibernate", "休眠"),
    description: deleting
      ? (needsStop ? t("This machine will be stopped and permanently deleted.", "将先停止该机器，然后永久删除。")
        : t("This machine will be permanently deleted.", "将永久删除该机器。"))
      : cancelTasks ? t("Cancel active persistent tasks and end the current execution. The guest disk is retained.", "取消正在运行的持久任务并结束当前运行。客户机磁盘将保留。")
        : t("Save the complete running state, including memory, for a later resume.", "保存包括内存在内的完整运行状态，稍后可从此恢复。"),
    destructive: deleting || cancelTasks,
    fields: deleting || cancelTasks ? [] : [{ name: "allow_active_tasks", label: t("Include active persistent tasks", "包含正在运行的持久任务"), type: "checkbox" }],
    act: (f) => deleting
      ? actions.mutate(path, { expected_generation: m.binding_generation },
        { method: "DELETE", revision: m.revision })
      : cancelTasks ? stopMachine(m, actions, true)
        : mutate(kind, f.has("allow_active_tasks") ? (kind === "hibernate"
          ? { activity_policy: { allow_active_tasks: true } } : { allow_active_tasks: true }) : {}),
  })
}

function forkMemoryField(capability?: Capability): Field {
  const { available, observation, native, kernelCow } = forkMemorySupport(capability)
  const autoAvailable = native || kernelCow
  let note = capability?.message || capability?.reason_code || t("Fork has not been verified for this source.", "尚未验证此机器能否创建分支。")
  if (available) {
    if (kernelCow) note = t("Auto automatically uses Kernel CoW on this Worker.", "此工作节点会自动使用内核写时复制。")
    else if (native) note = t("Auto uses Native memory fork on this host kernel.", "此宿主机会自动使用原生内存分支。")
    else note = observation?.unavailable_reason || t("This execution has not reported a supported RAM backend.", "当前运行实例尚未报告可用的内存后端。")
  }
  return {
    name: "memory_fork_backend",
    label: t("Memory backend", "内存后端"),
    value: autoAvailable ? "auto" : "",
    options: [
      { value: "auto", label: t("Auto (optimal)", "自动选择"), disabled: !autoAvailable },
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
  const deep = bundleBound(m)
  actions.dialog({
    title: independent ? t("Fork machine", "创建机器分支") : live ? t("Live Fork", "创建实时分支") : t("Clone machine", "克隆机器"),
    submit: live ? t("Create fork", "创建分支") : t("Create clone", "创建克隆"),
    description: independent ? t("Branch the running state into an independent child machine.", "从当前运行状态创建独立的子机器。")
      : live
      ? t("Branch the running execution. Parent and child continue from the same point.", "从当前运行状态创建分支，源机器与子机器从同一时刻继续运行。")
      : t("Clone the stopped disk into a fresh standalone machine.", "从已停止机器的磁盘克隆一台独立机器。"),
    fields: [
      {
        name: "child_name",
        label: t("Child machine name", "子机器名称"),
        value: m.name + (live ? "-fork" : "-clone"),
        required: true,
      },
      ...(live && m.visibility === "shared" ? [{ name: "shared", label: t("Share the Fork with the organization", "与组织共享分支"), type: "checkbox" as const }] : []),
      ...(independent ? [forkMemoryField(m.capabilities?.["state.independent_fork"])] : []),
      ...(live && deep ? [{ name: "isolated", label: t("Isolate the new machine", "隔离新机器"), type: "checkbox" as const }] : []),
    ],
    act: (f) =>
      actions.mutate(
        "machines/" + segment(m.machine_id) + (live ? "/forks" : "/clones"),
        {
          child_name: str(f, "child_name"),
          expected_generation: m.binding_generation,
          ...(live && f.has("shared") ? { visibility: "shared" } : {}),
          ...(live ? {} : { copy_policy: "managed_clean" }),
          ...(live && deep && f.has("isolated") ? { isolated: true } : {}),
          ...(independent ? { require_independent: true, ...forkMemoryRequest(f) } : {}),
        },
        { revision: m.revision },
      ),
  })
}

export function forkBatchDialog(m: Machine, actions: Actions) {
  const managedAvailable = !fixtureScene && machinePowerState(m) === "running"
  actions.dialog({
    title: t("Fork machines", "创建机器分支"),
    description: t("Create independent children from one source capture.", "从同一份状态副本创建独立的子机器。") +
      (!fixtureScene && !managedAvailable ? t(" Managed Fork options require a running source.", " 源机器运行时可使用托管分支选项。") : ""),
    submit: t("Fork batch", "批量创建分支"),
    fields: [{ name: "children", label: t("Child names, one per line", "子机器名称，每行一个"), type: "textarea", required: true },
      forkMemoryField(m.capabilities?.["state.fork_batch"]),
      { name: "isolated", label: t("Isolate the new machines", "隔离新机器"), type: "checkbox" },
      ...(managedAvailable ? [
        { name: "managed_agent_sessions", label: t("Record Agent sessions for adoption", "记录可接管的智能体会话"), type: "checkbox" as const },
        { name: "managed_automations", label: t("Copy Automation jobs in the paused state", "复制自动化任务，初始状态为暂停"), type: "checkbox" as const },
      ] : []),
      { name: "best_effort", label: t("Create as many children as the Worker can admit", "在工作节点可用容量内尽可能多地创建子机器"), type: "checkbox" }],
    act: (f) => actions.mutate("machines/" + segment(m.machine_id) + "/fork-batches", {
      expected_generation: m.binding_generation,
      require_independent: true,
      ...forkMemoryRequest(f),
      ...(f.has("isolated") ? { isolated: true } : {}),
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
  if (deep && (power === "stopped" || power === "hibernated")) return true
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
  const dormantFork = deep && (power === "hibernated" || power === "stopped")
  const independentCap = m.capabilities?.["state.independent_fork"]
  const batchCap = m.capabilities?.["state.fork_batch"]
  const supportsIndependent = deep && fullStateBlock(m, "state.independent_fork") === undefined
  const supportsBatch = canCapture && deep && fullStateBlock(m, "state.fork_batch") === undefined
  const memCap = supportsBatch ? batchCap : independentCap
  const memSupport = forkMemorySupport(memCap)
  const autoAvailable = memSupport.native || memSupport.kernelCow

  const [count, setCount] = useState(initialCount)
  const [baseName, setBaseName] = useState(() => m.name + (stoppedClone ? "-clone" : "-fork"))
  const [customNames, setCustomNames] = useState(false)
  const [namesText, setNamesText] = useState("")
  const [backend, setBackend] = useState<MemoryForkBackend | "">("auto")
  const [managedAgents, setManagedAgents] = useState(false)
  const [managedAutomations, setManagedAutomations] = useState(true)
  const [isolated, setIsolated] = useState(false)
  const [shared, setShared] = useState(false)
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
      setIsolated(false)
      setShared(false)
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
  const canSubmit = targetNames.length > 0 && new Set(targetNames).size === targetNames.length && (canCapture || stoppedClone || dormantFork)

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
          ...(shared ? { visibility: "shared" } : {}),
          ...(isolated ? { isolated: true } : {}),
          ...(chosenBackend ? { memory_fork_backend: chosenBackend } : {}),
          ...(power === "running" && managedAgents ? { managed_agent_sessions: true } : {}),
          ...(!managedAutomations ? { managed_automations: false } : {}),
          ...(bestEffort ? { admission: "best_effort" } : {}),
          children: targetNames.map(name => ({ name })),
        }, { revision: m.revision })
      } else {
        op = await actions.mutate<Operation>("machines/" + segment(m.machine_id) + "/forks", {
          child_name: targetNames[0],
          expected_generation: m.binding_generation,
          ...(shared ? { visibility: "shared" } : {}),
          ...(deep && isolated ? { isolated: true } : {}),
          ...(deep && !managedAutomations ? { managed_automations: false } : {}),
          ...(supportsIndependent || dormantFork ? { require_independent: true, ...(canCapture && chosenBackend ? { memory_fork_backend: chosenBackend } : {}) } : {}),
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
    title={stoppedClone ? t(`Clone ${m.name}`, `克隆 ${m.name}`) : t(`Fork ${m.name}`, `从 ${m.name} 创建分支`)}
    description={power === "stopped"
      ? t("Source is stopped. Cloning copies the retained disk and cold-starts a fresh machine.", "源机器已停止。将复制其磁盘并冷启动一台独立机器。")
      : power === "hibernated"
      ? t("Restore the saved disk and memory in a new machine. The source stays hibernated.", "在新机器中恢复已保存的磁盘和内存，源机器继续休眠。")
      : t("Branch the live memory and disk state into independent machine(s). The optimal memory engine is selected automatically.", "从当前内存和磁盘状态创建独立的子机器。平台会自动选择内存后端。")}
    footer={current ? <Button variant="secondary" onClick={() => onOpenChange(false)}>{t("Done", "完成")}</Button> : <>
      <Button variant="ghost" onClick={() => onOpenChange(false)} disabled={busy}>{t("Cancel", "取消")}</Button>
      <Button variant="default" type="submit" form="unified-fork-form" disabled={busy || !canSubmit}>
        {busy ? t("Forking…", "正在创建分支…") : stoppedClone ? t("Create clone", "创建克隆") : targetNames.length > 1 ? t(`Fork ${targetNames.length} machines`, `创建 ${targetNames.length} 个分支`) : t("Create fork", "创建分支")}
      </Button>
    </>}>
    {current ? <div className="stack" role="status">
      <div className="row">
        <State value={current.state} />
        <strong>{label(current.stage)}</strong>
        {selectedBackend && <span>{t("Engine:", "内存后端")}{" "}<code>{memoryForkBackendLabel(selectedBackend as MemoryForkBackend)}</code></span>}
      </div>
      {Boolean(current.children?.length) && <>
        <p>{readyChildren} / {totalChildren}{" "}{t("forked machines ready", "台子机器已就绪")}</p>
        <div className="rows">
          {current.children?.map(child => <div className="row" key={child.ordinal}>
            {child.state === "ready"
              ? <a href={machineHref(child.machine_id)} onClick={() => onOpenChange(false)}>{targetNames[child.ordinal] ?? t("Forked machine", "子机器")}</a>
              : <span>{targetNames[child.ordinal] ?? t("Forked machine", "子机器")}</span>}
            <State value={child.state} />
            {child.error_code && <code>{child.error_code}</code>}
          </div>)}
        </div>
      </>}
      <Callout error={observed.error} />
      {current.error && <div className="callout" role="alert"><strong>{current.error.code}</strong><span>{friendlyText(current.error.message)}</span></div>}
      <div className="actions">
        <a href={"#/operations/" + segment(current.operation_id)} onClick={() => onOpenChange(false)}>{t("View operation", "查看操作")}</a>
        {!current.children?.length && current.state === "succeeded" && typeof current.result?.child_machine_id === "string" &&
          <a href={machineHref(current.result.child_machine_id)} onClick={() => onOpenChange(false)}>{t("Open forked machine", "打开子机器")}</a>}
      </div>
    </div> : <form id="unified-fork-form" className="stack" onSubmit={submit}>
      {supportsBatch && !stoppedClone && <div className="field">
        <span>{t("Count", "数量")}</span>
        <div className="actions">
          {forkCountPresets.map(preset => (
            <Button key={preset} size="sm" variant={effectiveCount === preset && !customNames ? "default" : "outline"}
              onClick={() => { setCustomNames(false); setCount(preset) }}>
              {preset === 1 ? t("1 machine", "1 台机器") : t(`${preset} machines`, `${preset} 台机器`)}
            </Button>
          ))}
          <input type="number" min={1} max={20} aria-label={t("Fork count", "分支数量")} style={{ width: 72 }}
            value={effectiveCount} onChange={event => { setCustomNames(false); setCount(Number(event.target.value) || 1) }} />
        </div>
      </div>}

      {!customNames ? <label className="field">
        <span>{effectiveCount > 1 ? t("Name prefix", "名称前缀") : t("New machine name", "新机器名称")}</span>
        <input autoFocus value={baseName} required disabled={busy}
          onChange={event => setBaseName(event.target.value)} placeholder={m.name + "-fork"} />
        {effectiveCount > 1 && <small>{t("Creates", "将创建")}{" "}{baseName.trim() || "fork"}-1 … {baseName.trim() || "fork"}-{effectiveCount}</small>}
      </label> : <label className="field">
        <span>{t("Child names (one per line, max 20)", "子机器名称（每行一个，最多 20 个）")}</span>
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
          <span>{t("Customize individual child names", "自定义各子机器名称")}</span>
        </label>
      )}

      {!stoppedClone && m.visibility === "shared" && <label className="row" style={{ gap: 8 }}>
        <input type="checkbox" checked={shared} onChange={event => setShared(event.target.checked)} />
        <span>{t("Share the Fork with the organization", "与组织共享分支")}</span>
      </label>}
      {deep && canCapture && <details className="disclosure">
        <summary>{t("Advanced options", "高级选项")}</summary>
        <div className="stack" style={{ paddingTop: 8 }}>
          <label className="row" style={{ gap: 8 }}><input type="checkbox" checked={isolated} onChange={event => setIsolated(event.target.checked)} /><span>{t("Isolate the new machines", "隔离新机器")}</span></label>
          <label className="field">
            <span>{t("Memory backend", "内存后端")}</span>
            <select aria-label={t("Memory backend", "内存后端")} value={backend} onChange={event => setBackend(event.target.value as MemoryForkBackend | "")}>
              <option value="auto" disabled={!autoAvailable}>{t("Auto (", "自动 (")}{memSupport.kernelCow ? t("Kernel CoW", "内核写时复制") : t("Native", "原生")})</option>
              <option value="kernel_cow" disabled={!memSupport.kernelCow}>{memoryForkBackendLabel("kernel_cow")}</option>
              <option value="native" disabled={!memSupport.native}>{memoryForkBackendLabel("native")}</option>
            </select>
            <small>{memSupport.kernelCow ? t("Kernel CoW is available and selected automatically.", "已自动选择可用的内核写时复制。") : t("Uses Native layered CoW on this host kernel.", "使用宿主机内核的原生分层写时复制。")}</small>
          </label>
          {supportsBatch && power === "running" && <>
            <label className="row" style={{ gap: 8 }}><input type="checkbox" checked={managedAgents} onChange={event => setManagedAgents(event.target.checked)} /><span>{t("Record Agent sessions for adoption", "记录可接管的智能体会话")}</span></label>
          </>}
          <label className="row" style={{ gap: 8 }}><input type="checkbox" checked={managedAutomations && !isolated} disabled={isolated} onChange={event => setManagedAutomations(event.target.checked)} /><span>{t("Copy Automation jobs in paused state", "复制自动化任务，初始状态为暂停")}</span></label>
          {supportsBatch && effectiveCount > 1 && (
            <label className="row" style={{ gap: 8 }}><input type="checkbox" checked={bestEffort} onChange={event => setBestEffort(event.target.checked)} /><span>{t("Best-effort admission (create as many as fit)", "尽力创建（以节点容量为限）")}</span></label>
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

function ConnectionInfo({ machine }: { machine: Machine }) {
  const { items, error } = useCollection<Service>("machines/" + segment(machine.machine_id) + "/services", machine.revision)
  const [copiedCommand, setCopiedCommand] = useState(""),
    [copyError, setError] = useState<unknown>()
  const service = items?.find((item) => item.protocol === "ssh" && item.enabled !== false)
  const commands = "pock ssh " + machineCLIArg(machine.name, true)
  const managed = hasManagedSSH(machine)
  const direct = hasVerifiedSSHHostKey(machine)
  const copied = commands === copiedCommand
  return <section aria-label={t("SSH with pock", "使用 pock 连接 SSH")}>
    <div className={consoleStyles.connectionLabel}><h3>SSH</h3><span>{t("Connect using OpenSSH", "使用 OpenSSH 连接")}</span></div>
    <Callout error={error || copyError} />
    {managed || service ? <>
      <div className={consoleStyles.commands}>
        <pre>{fixtureScene === "30" ? "$ " + commands : commands}</pre>
        <Button size="sm" variant="outline" className={consoleStyles.copyCommand} aria-label={copied ? t("SSH commands copied", "已复制 SSH 命令") : t("Copy SSH commands", "复制 SSH 命令")}
          onClick={() => navigator.clipboard.writeText(commands).then(() => setCopiedCommand(commands)).catch(setError)}>
          {copied ? <><Check />{" "}{t("Copied", "已复制")}</> : <><Copy />{" "}{t("Copy", "复制")}</>}
        </Button>
      </div>
      <details className={consoleStyles.sshHint}><summary>{t("SSH setup", "SSH 配置")}</summary>
      {managed ? <p className={consoleStyles.sshHint}>{t("Managed SSH is configured. When you connect, the platform checks your permission to manage this machine and authorizes your SSH public key for this session.", "已配置托管 SSH。连接时平台会检查你的管理权限，并为本次会话授权 SSH 公钥。")}
        {machine.capabilities?.["access.managed_ssh"]?.constraints?.host_key_status === "observed" && t(" The platform has observed the host key for this execution.", " 平台已记录当前运行实例的主机密钥。")}
        {" "}{t("After CLI login, OpenSSH and editors can use the generated", "登录 CLI 后，OpenSSH 和编辑器可使用")}{" "}<code>NAME.sandbox</code>{" "}{t("alias for a unique eligible name.", "别名访问名称唯一的机器。")}</p>
        : direct && <p className={consoleStyles.sshHint}>{t("Use a public key authorized for your Guest SSH user.", "使用已获客户机 SSH 用户授权的公钥。")}</p>}
      {!managed && service && <p className={consoleStyles.sshHint}>{t("Save the output of", "将以下命令的输出保存到")} <code>pock ssh-host-key {machineCLIArg(machine.name)}</code> {t("in", "文件")} <code>~/.ssh/sandbox_known_hosts</code>. {t("Generate the OpenSSH configuration with", "生成 OpenSSH 配置：")} <code>pock ssh-config {machineCLIArg(machine.name)}</code>.</p>}
      {service && <p className={consoleStyles.sshHint}>{t("For a published SSH service with an enrolled key, run", "使用已登记的密钥连接已发布的 SSH 服务：")}{" "}<code>pock ssh --legacy {machineCLIArg(machine.name, true)}</code>.</p>}
      </details>
    </> : !items && !error ? <p role="status">{t("Checking published services…", "正在检查已发布的服务…")}</p> : items ? <p className={consoleStyles.sshHint}><a href={"#/machines/" + segment(machine.machine_id) + "/networking"}>{t("Publish an SSH service", "发布 SSH 服务")}</a>{" "}{t("for guest port 22 to connect.", "到客户机的 22 端口，即可连接。")}</p> : null}
  </section>
}

export function ConnectDialog({ machine, actions, open, onOpenChange }: {
  machine: Machine; actions: Actions; open: boolean; onOpenChange: (open: boolean) => void
}) {
  return <Modal open={open} onOpenChange={onOpenChange} size="md" className={consoleStyles.connectDialog}
    title={t(`Open ${machine.name}`, `打开 ${machine.name}`)} description={t("Pick how you want to get into this machine.", "选择连接这台机器的方式。")}>
    <div className={consoleStyles.connectBody}>
      <ConnectionInfo machine={machine} />
      <section aria-label={t("Web", "网页连接")}>
        <div className={consoleStyles.connectionLabel}><h3>{t("Web", "网页连接")}</h3></div>
        <div className={consoleStyles.connectionLinks}>
        <Button className={consoleStyles.terminalHero} asChild>
          <a href={terminalHref(machine.machine_id)} target="_blank" rel="noopener noreferrer" onClick={() => onOpenChange(false)}>
            <i><SquareTerminal size={17}/></i><span><strong>{t("Web terminal", "网页终端")}</strong><small>{t("Interactive guest shell", "连接客户机 Shell")}</small></span>
          </a>
        </Button>
        <Button className={consoleStyles.connectionLink} variant="outline" asChild>
          <a href={desktopHref(machine.machine_id)} target="_blank" rel="noopener noreferrer" onClick={() => onOpenChange(false)}>
            <i><Monitor size={17}/></i><span><strong>{t("Desktop (VNC)", "图形桌面 (VNC)")}</strong><small>{t("Open lightweight GUI desktop", "打开轻量 Linux 桌面")}</small></span>
          </a>
        </Button>
      </div>
      </section>
      {fixtureScene === "30" ? <ConnectionPreview /> : <>
        <LiveEditorAndMobileGuide machine={machine} />
        <a className={consoleStyles.sessionsLink} href={machineHref(machine.machine_id, "terminal")} onClick={() => onOpenChange(false)}><Waypoints size={15} />{" "}{t("Browse existing sessions", "浏览现有会话")}</a>
      </>}
      <details className="disclosure"><summary>{t("Gateway settings", "网关设置")}</summary>
        <MachineWebAddress machine={machine} actions={actions} revision={machine.revision} />
      </details>
    </div>
  </Modal>
}

function LiveEditorAndMobileGuide({ machine }: { machine: Machine }) {
  const [copiedTarget, setCopiedTarget] = useState("")
  const managed = hasManagedSSH(machine)
  const aliasName = machine.name.toLowerCase()
  const hostAlias = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(aliasName) ? aliasName + ".sandbox" : undefined
  const sshCmd = "pock ssh " + machineCLIArg(machine.name, true)
  const editors = [
    { name: "VS Code", icon: CodeXml, cmd: `code --remote ssh-remote+${hostAlias} ${guestWorkspace}` },
    { name: "Cursor", icon: Box, cmd: `cursor --remote ssh-remote+${hostAlias} ${guestWorkspace}` },
    { name: "Antigravity", icon: AppWindow, cmd: `ssh ${hostAlias}` },
    { name: "Zed", icon: Feather, cmd: `zed ssh://${hostAlias}${guestWorkspace}` },
  ]
  const copy = (labelKey: string, text: string) => {
    void navigator.clipboard.writeText(text).then(() => setCopiedTarget(labelKey)).catch(() => {})
  }
  return <>
    <section aria-label={t("Editors", "编辑器")}>
      <div className={consoleStyles.connectionLabel}><h3>{t("Editors", "编辑器")}</h3><span>{t("Click to copy Remote-SSH launch command", "点击复制 Remote-SSH 启动命令")}</span></div>
      {hostAlias && !managed && <p className={consoleStyles.sshHint}>{t("To use this alias with a published SSH service, save the host key, then set Host in the generated configuration to", "使用已发布的 SSH 服务时，请保存主机密钥，并将生成的 SSH 配置中的 Host 设为")} <code>{hostAlias}</code>.</p>}
      {hostAlias ? <div className={consoleStyles.editors}>{editors.map(({ name, icon: Icon, cmd }) => (
        <button type="button" className={consoleStyles.editor} key={name} title={cmd}
          onClick={() => copy(name, cmd)}>
          <i><Icon size={18} /></i>
          <span>{copiedTarget === name ? t("Copied!", "已复制") : name}</span>
        </button>
      ))}</div> : <p className={consoleStyles.sshHint}>{t("Editor SSH aliases require a DNS-compatible machine name.", "编辑器 SSH 别名需要符合 DNS 规则的机器名称。")}</p>}
    </section>
    <section aria-label={t("Mobile SSH", "移动端 SSH")}>
      <div className={consoleStyles.connectionLabel}><h3>{t("Mobile SSH", "移动端 SSH")}</h3><span>Termius / Blink / iSH</span></div>
      <div className={consoleStyles.commands}>
        <pre>{sshCmd}</pre>
        <Button size="sm" variant="outline" className={consoleStyles.copyCommand}
          onClick={() => copy("mobile", sshCmd)}>
          {copiedTarget === "mobile" ? <><Check />{" "}{t("Copied", "已复制")}</> : <><Smartphone size={14} />{" "}{t("Copy", "复制")}</>}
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
    <section aria-label={t("Editors", "编辑器")}>
      <div className={consoleStyles.connectionLabel}><h3>{t("Editors", "编辑器")}</h3><span>{t("SSH setup preview", "SSH 配置预览")}</span></div>
      <div className={consoleStyles.editors}>{editors.map(({ name, icon: Icon }) =>
        <div className={consoleStyles.editor} key={name}><i><Icon size={18} /></i><span>{name}</span></div>
      )}</div>
    </section>
    <section aria-label={t("Mobile", "移动端")}>
      <div className={consoleStyles.connectionLabel}><h3>{t("Mobile", "移动端")}</h3></div>
      <div className={consoleStyles.phoneCard}>
        <div className={consoleStyles.qr}><PreviewQR /></div>
        <div><strong>{t("Scan with your phone", "用手机扫描")}</strong>
          <p>{t("This example QR code displays a preview message.", "此二维码仅用于预览。")}</p>
          <span>{t("Connection details and tokens", "连接信息与令牌")}</span>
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
  const [connect, setConnect] = useState(fixtureScene === "30" && surface === "detail")
  const [forkOpen, setForkOpen] = useState(false)
  useEffect(() => {
    if (!connect && !forkOpen) return
    const dismiss = () => { setConnect(false); setForkOpen(false) }
    window.addEventListener("hashchange", dismiss)
    return () => window.removeEventListener("hashchange", dismiss)
  }, [connect, forkOpen])
  const connectButton = useRef<HTMLButtonElement>(null)
  const changeConnect = (open: boolean) => {
    setConnect(open)
    if (!open) requestAnimationFrame(() => connectButton.current?.focus())
  }
  const power = machinePowerState(m)
  const deep = bundleBound(m)
  const pending = actions.powerPending.has(m.machine_id)
  const change = (kind: string) => changePower(m, actions, kind)
  const running = power === "running",
    paused = !deep && (power === "hibernated" || m.observed_state === "paused" && m.availability !== "unknown"),
    cold = ["created", "stopped"].includes(power)
  const canCapture = running || power === "standby"
  const forkable = canForkMachine(m)
  const forkLabel = !canCapture && power === "stopped" && !deep ? t("Clone", "克隆") : t("Fork", "创建分支")
  const nativePowerActions = [
    { key: "lifecycle.standby", name: t("Standby", "待机"), icon: Moon, available: running, act: () => change("standby") },
    { key: "state.hibernate", name: t("Hibernate", "休眠"), icon: Moon, available: canCapture, act: () => change("hibernate") },
  ]
  return (
    <div className={consoleStyles.workspaceActions} data-surface={surface}>
      <Button className={consoleStyles.openButton} ref={connectButton} variant={compact && !surface ? "ghost" : "default"} size={compact && !surface ? "icon-sm" : "sm"}
        aria-label={t("Open ", "打开 ") + m.name} onClick={() => changeConnect(true)}>
        <ExternalLink />{(!compact || surface) && t("Open", "打开")}
      </Button>
      {surface === "detail" && running && <Button variant="outline" size="sm" asChild>
        <a href={desktopHref(m.machine_id)} target="_blank" rel="noopener noreferrer"><Monitor />{t("Desktop", "桌面")}</a>
      </Button>}
      {surface === "detail" && <div className={consoleStyles.powerActions}>
        <Button variant="outline" size="sm" disabled={!forkable} onClick={() => setForkOpen(true)}><GitFork size={13} />{forkLabel}</Button>
        <Button variant="outline" size="sm" disabled={Boolean(captureBlock)} title={captureBlock} onClick={capture}>{t("Snapshot", "快照")}</Button>
        {cold && <Button variant="outline" size="sm" disabled={pending} onClick={() => change("start")}>{t("Start", "启动")}</Button>}
        {running && deep && nativePowerActions.map(({ key, name, available, act }) => {
          const reason = fullStateBlock(m, key)
          return <Button key={key} variant="outline" size="sm" disabled={pending || !available || Boolean(reason)} title={reason} onClick={act}>{name}</Button>
        })}
        {running && !deep && <Button variant="outline" size="sm" disabled={pending || m.capabilities?.pause?.supported === false}
          onClick={() => change("pause")}>{t("Hibernate", "休眠")}</Button>}
        {canCapture && <Button variant="outline" size="sm" disabled={pending || running && deep && Boolean(fullStateBlock(m, "lifecycle.stop"))}
          onClick={() => change("stop")}>{t("Stop", "停止")}</Button>}
        {(power === "standby" || power === "hibernated") && <Button variant="outline" size="sm"
          disabled={pending || deep && power === "standby" && Boolean(fullStateBlock(m, "lifecycle.standby_wake"))}
          onClick={() => change(wakeAction(m))}>{t("Wake", "唤醒")}</Button>}
      </div>}
      {surface === "detail" && <div className={consoleStyles.mobileConsoles}>
        <Button variant="outline" asChild><a href={terminalHref(m.machine_id)} target="_blank" rel="noopener noreferrer"><SquareTerminal />{t("Web terminal", "网页终端")}</a></Button>
      </div>}
      <ConnectDialog machine={m} actions={actions} open={connect} onOpenChange={changeConnect} />
      <ForkMachineDialog machine={m} actions={actions} open={forkOpen} onOpenChange={setForkOpen} />
      <DropdownMenu modal={false}>
        <DropdownMenuTrigger asChild>
          <Button className={surface === "detail" ? consoleStyles.extraActions : undefined} size="icon-sm" variant={compact ? "ghost" : "outline"} aria-label={t("Actions for ", "操作： ") + m.name}>
            <Ellipsis />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="min-w-48">
          <DropdownMenuItem onSelect={() => changeConnect(true)}>
            <Cable />
            {t("Connection options", "连接选项")}
          </DropdownMenuItem>
          <DropdownMenuItem disabled={!forkable} onSelect={() => setForkOpen(true)}>
            <GitFork />
            {forkLabel}…
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          {deep && nativePowerActions.map(({ key, name, icon: Icon, available, act }) => {
            const reason = fullStateBlock(m, key)
            return <DropdownMenuItem key={key} disabled={pending || !available || Boolean(reason)} title={reason} onSelect={act}>
              <Icon />{name}
            </DropdownMenuItem>
          })}
          {!deep && running && (
            <DropdownMenuItem disabled={pending || m.capabilities?.pause?.supported === false} onSelect={() => change("pause")}>
              <Moon />
              {t("Hibernate", "休眠")}
            </DropdownMenuItem>
          )}
          {paused && (
            <DropdownMenuItem disabled={pending} onSelect={() => change("resume")}>
              <Play />
              {t("Resume", "恢复运行")}
            </DropdownMenuItem>
          )}
          {cold && (
            <DropdownMenuItem disabled={pending} onSelect={() => change("start")}>
              <Play />
              {t("Start", "启动")}
            </DropdownMenuItem>
          )}
          {!paused && (power === "standby" || power === "hibernated") && <DropdownMenuItem
            disabled={pending || deep && power === "standby" && Boolean(fullStateBlock(m, "lifecycle.standby_wake"))}
            title={deep && power === "standby" ? fullStateBlock(m, "lifecycle.standby_wake") : undefined}
            onSelect={() => change(wakeAction(m))}>
            <Zap />{t("Wake", "唤醒")}
          </DropdownMenuItem>}
          {canCapture && (
            <DropdownMenuItem disabled={pending || running && deep && Boolean(fullStateBlock(m, "lifecycle.stop"))} title={deep ? fullStateBlock(m, "lifecycle.stop") : undefined} onSelect={() => change("stop")}>
              <Power />
              {t("Cold stop", "冷关机")}
            </DropdownMenuItem>
          )}
          {running && <DropdownMenuItem disabled={pending || deep && Boolean(fullStateBlock(m, "lifecycle.stop"))}
            title={deep ? fullStateBlock(m, "lifecycle.stop") : undefined} onSelect={() => change("reboot")}>
            <RotateCw />{t("Reboot", "重启")}
          </DropdownMenuItem>}
          {!deep && canCapture && <DropdownMenuItem disabled={pending} onSelect={() => change("stop-and-cancel")}>
            <Power />{t("Stop and cancel tasks…", "停止并取消任务…")}
          </DropdownMenuItem>}
          <DropdownMenuSeparator />
          <DropdownMenuItem
            className="text-destructive-foreground"
            disabled={pending}
            onSelect={() => change("delete")}
          >
            <Trash2 />
            {t("Delete machine", "删除机器")}
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  )
}
