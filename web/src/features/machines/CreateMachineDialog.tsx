import { useAdvancedMode } from "../../advanced-mode"
import { t } from "../../i18n"
import { friendlyText, hasOpaqueID, runtimeOptionLabel } from "../../display"
import { useEffect, useRef, useState } from "react"
import type { FormEvent } from "react"
import { CircleHelp, RefreshCw } from "lucide-react"
import { operation, PlatformError } from "../../../../sdk/typescript/src/index"
import type { BootMode, Control, CreateMachine, CreateMachineFromSnapshot, Machine, MemoryForkProfile, Operation, PrivateNetwork, RuntimeProfile, Volume } from "../../../../sdk/typescript/src/index"
import { suggestMachineName } from "../../../../sdk/typescript/src/machine-name"
import { api, fixtureScene, segment, useCollection } from "../../api"
import { Callout, label, networkModes, useRemote } from "../../common"
import type { Actions } from "../../main"
import { kernelCowProfile, memoryForkProfileLabel } from "../../memory-fork"
import { Button, Modal, StatusBadge } from "../../ui"
import { provisionDataDisk } from "./provisionDataDisk"
import type { DiskSetup } from "./provisionDataDisk"
import styles from "./machines.module.css"

type Template = {
  template_id?: string
  id?: string
  name: string
  version: number
  root_disk_bytes?: number
  spec?: { boot_mode?: BootMode }
}
type TeamSnapshot = { team_id: string; team_name: string; snapshot_name: string }
type OrganizationControl = Control & { principal?: { organization_id?: string } }
type MachineRequest = CreateMachine | CreateMachineFromSnapshot

const explicitSnapshot = "snapshot:"
const teamSource = (team: string) => "team:" + team
const presets = [
  { cpu: 1, memory: 512 },
  { cpu: 1, memory: 1024 },
  { cpu: 2, memory: 2048 },
  { cpu: 4, memory: 4096 },
  { cpu: 4, memory: 8192 },
  { cpu: 8, memory: 16384 },
]
const encoder = new TextEncoder()
const positiveInteger = (value: number) => Number.isSafeInteger(value) && value > 0
const supports = (profile: RuntimeProfile | undefined, key: string) =>
  profile?.capabilities[key]?.status === "supported" && profile.capabilities[key].supported

function nameError(value: string) {
  if (!value.trim()) return t("Enter a machine name.", "请输入机器名称。")
  if (encoder.encode(value).length > 255) return t("Use a name of at most 255 bytes.", "名称最多 255 字节。")
  if (value.includes("\0")) return t("Remove the null character from the name.", "名称不能包含空字符。")
}

function normalizeMountPath(value: string) {
  let trimmed = value.trim()
  if (trimmed === "~") trimmed = "/home/pock"
  else if (trimmed.startsWith("~/")) trimmed = "/home/pock/" + trimmed.slice(2)
  if (trimmed.length > 1) return trimmed.replace(/\/+$/, "")
  return trimmed
}

function mountPathError(value: string) {
  const normalized = normalizeMountPath(value)
  if (!normalized || normalized[0] !== "/") return t("Enter an absolute mount path or ~/path, such as ~/data.", "请输入挂载路径，例如 ~/data 或 /home/pock/data。")
  if (normalized === "/") return t("Cannot mount a data disk at /.", "不能将数据盘挂载到根目录 /。")
  if (normalized.includes("//") || normalized.includes("\0") || normalized.split("/").some(part => part === "." || part === "..")) {
    return t("Mount path must be a clean absolute path without // or .. segments.", "挂载路径不能包含 //、. 或 ..。")
  }
  if (/^\/(dev|proc|sys)(\/|$)/.test(normalized)) {
    return t("Cannot mount a data disk under /dev, /proc, or /sys.", "不能将数据盘挂载到 /dev、/proc 或 /sys 下。")
  }
}

export function CreateMachineDialog({ actions, defaultBoot = "oci", revision, machines, close }: {
  actions: Actions
  defaultBoot?: BootMode
  revision: number
  machines?: Machine[]
  close: () => void
}) {
  const advanced = useAdvancedMode()
  const reference = ["03", "36", "43"].includes(fixtureScene ?? "")
  const preview = reference || fixtureScene === "create-suggesting"
  const control = useRemote<OrganizationControl>("control", revision)
  const organization = control.data?.principal?.organization_id
  const teamSnapshots = useCollection<TeamSnapshot>(
    organization ? "organizations/" + segment(organization) + "/team-default-snapshots" : "", revision)
  const defaults = teamSnapshots.items ?? []
  const singleDefault = defaults.length > 0 && defaults.every(item => item.snapshot_name === defaults[0].snapshot_name) ? defaults[0] : undefined
  const templates = useCollection<Template>("templates", revision)
  const choices = (templates.items ?? []).flatMap(template => {
    const id = template.template_id ?? template.id
    return id ? [{ ...template, id, system: template.spec?.boot_mode === "system" }] : []
  })
  const anySystem = choices.some(template => template.system)
  const profiles = useCollection<RuntimeProfile>(anySystem ? "runtime-profiles" : "", revision)
  const systemRuntimes = (profiles.items ?? []).filter(profile => supports(profile, "boot.system"))
  const usable = choices.filter(item => !item.system || systemRuntimes.length > 0)
  const preferredBoot = control.data?.default_boot_mode ?? defaultBoot
  const matching = usable.filter(item => item.system === (preferredBoot === "system"))
  const preferred = (matching.length ? matching : usable).reduce<typeof usable[number] | undefined>(
    (latest, item) => !latest || item.version > latest.version ? item : latest, undefined,
  )
  const [selectedSource, setSelectedSource] = useState("")
  const [snapshotName, setSnapshotName] = useState("")
  const source = selectedSource || (singleDefault ? teamSource(singleDefault.team_id) : preferred?.id || "")
  const team = defaults.find(item => teamSource(item.team_id) === source)
  const restore = source === explicitSnapshot || Boolean(team)
  const selected = choices.find(item => item.id === source)
  const system = selected?.system === true
  const networks = useCollection<PrivateNetwork>(system ? "networks" : "", revision)
  const volumes = useCollection<Volume>(system ? "volumes" : "", revision)
  const [diskChoice, setDiskChoice] = useState("0")
  const [volumeID, setVolumeID] = useState("")
  const [volumePath, setVolumePath] = useState("~/data")
  const [volumeReadOnly, setVolumeReadOnly] = useState(false)
  const independentVolumes = (volumes.items ?? []).filter(volume => volume.lifecycle === "persistent" && volume.state === "available")
  const inUse = (volume: Volume) => volume.attachments.some(attachment => attachment.mode === "rw" ||
    !volume.snapshots.some(snapshot => snapshot.generation_id === attachment.generation_id))
  const selectedVolume = diskChoice === "existing" ? independentVolumes.find(volume => volume.volume_id === volumeID && !inUse(volume)) : undefined
  const [runtimeID, setRuntimeID] = useState("")
  const remoteRuntimes = systemRuntimes.filter(item => item.worker_id && item.worker_id !== "local-worker")
  const hasWorkers = remoteRuntimes.length > 0
  const automatic = hasWorkers && !runtimeID && !selectedVolume
  const runtime = systemRuntimes.find(profile => profile.runtime_instance_id === (selectedVolume?.runtime_instance_id ?? runtimeID)) ?? systemRuntimes[0]
  const placementRuntimes = automatic ? remoteRuntimes : [runtime]
  const growthSupported = placementRuntimes.some(item => supports(item, "boot.live_compute_growth"))
  const kernelCowSupported = placementRuntimes.some(item => supports(item, "boot.kernel_cow_ram"))
  const matchingNetworks = (networks.items ?? []).filter(network => automatic
    ? remoteRuntimes.some(item => item.runtime_instance_id === network.runtime_instance_id)
    : network.runtime_instance_id === runtime?.runtime_instance_id)
  const availableNetworks = matchingNetworks.filter((network, index) =>
    matchingNetworks.findIndex(item => item.network_id === network.network_id) === index)

  const [name, setName] = useState(() =>
    fixtureScene === "36" ? "invalid name " + "x".repeat(250) : fixtureScene === "03" ? "amber-cedar" : ""
  )
  const [suggesting, setSuggesting] = useState(!preview || fixtureScene === "create-suggesting")
  const [suggestionError, setSuggestionError] = useState<unknown>()
  const suggestion = useRef<AbortController | undefined>(undefined)
  useEffect(() => {
    if (!preview) suggest("")
    return () => suggestion.current?.abort()
  }, [preview])
  const [region, setRegion] = useState("fra")
  const [isolated, setIsolated] = useState(false)
  const [owner, setOwner] = useState("")
  const [shared, setShared] = useState(false)
  const identity = control.data?.principal
  const canDelegate = identity?.organization_role === "admin" || identity?.organization_role === "owner"
  const members = useCollection<{principal_id: string; username: string}>(
    !preview && canDelegate && identity?.organization_id ? "organizations/" + segment(identity.organization_id) + "/members" : "", revision,
  )
  const [labels, setLabels] = useState("")
  const [custom, setCustom] = useState(false)
  const [inheritSize, setInheritSize] = useState(!preview)
  const [cpu, setCPU] = useState(2)
  const [memory, setMemory] = useState(2048)
  const [start, setStart] = useState(true)
  const [idlePolicy, setIdlePolicy] = useState("default")
  const [idleTimeout, setIdleTimeout] = useState(1800)
  const [storage, setStorage] = useState(20)
  const [overlay, setOverlay] = useState(10)
  const [customDisk, setCustomDisk] = useState("")
  const delegatedOwner = Boolean(owner)
  const effectiveDiskChoice = delegatedOwner ? "0" : diskChoice
  const selectedDiskGiB = effectiveDiskChoice === "existing" ? 0 : Number(effectiveDiskChoice === "custom" ? customDisk : effectiveDiskChoice)
  const dataDiskGiB = system ? selectedDiskGiB : 0
  const normalizedVolumePath = normalizeMountPath(volumePath)
  const mountIssue = effectiveDiskChoice !== "0" ? mountPathError(volumePath) : undefined
  const diskValid = !system || effectiveDiskChoice === "0" || (effectiveDiskChoice === "existing"
    ? Boolean(selectedVolume && runtime?.runtime_instance_id === selectedVolume.runtime_instance_id && !mountIssue)
    : positiveInteger(dataDiskGiB) && dataDiskGiB <= 4096 && !mountIssue)
  const [network, setNetwork] = useState("")
  const [networkMode, setNetworkMode] = useState("")
  const [growth, setGrowth] = useState(false)
  const [coldStart, setColdStart] = useState(false)
  const [memoryProfileMode, setMemoryProfileMode] = useState<"auto" | MemoryForkProfile>("auto")
  const launchCapability = automatic ? undefined : runtime?.capabilities?.["boot.kernel_cow_ram"]
  const kernelCowBlock = growth && growthSupported
    ? t("Turn off live CPU and RAM growth to use Kernel CoW.", "使用内核写时复制前，请先关闭在线 CPU 和内存扩容。")
    : kernelCowSupported ? undefined
      : launchCapability?.message || launchCapability?.reason_code ||
        (automatic ? t("No Worker has reported Kernel CoW launch support.", "尚无工作节点支持以内核写时复制模式启动。") : t("This Worker has not reported Kernel CoW launch support.", "此工作节点尚未报告对内核写时复制启动的支持。"))
  const [busy, setBusy] = useState(false)
  const inFlight = useRef(false)
  const [retry, setRetry] = useState<{ body: MachineRequest; diskGiB: number; mountPath: string }>()
  const [issue, setIssue] = useState<unknown>()
  const [receipt, setReceipt] = useState<Operation>()
  const [diskSetup, setDiskSetup] = useState<DiskSetup>()
  const setupController = useRef<AbortController>(undefined)
  useEffect(() => () => setupController.current?.abort(), [])
  const issueDetail = issue instanceof PlatformError ? issue.detail : undefined
  const operationID = receipt?.operation_id ?? (!diskSetup ? issueDetail?.operation_id : undefined)
  const observation = useRemote<Operation>(operationID ? operation(operationID) : "", revision)
  const current = retry?.diskGiB ? undefined : observation.data ?? receipt
  const isRetrievalOp = !receipt && Boolean(current) && !["create", "restore", "vm_restore"].includes(current!.kind)
  const complete = !busy && (diskSetup ? diskSetup.step === "done" :
    !isRetrievalOp && current?.state === "succeeded" && current.effect !== "partial" && current.effect !== "unknown")
  useEffect(() => { if (complete) close() }, [complete, close])
  const nameIssue = nameError(name)
  const loading = (!templates.items && !templates.error) || (system && !networks.items && !networks.error)
  const teamSourceLoading = organization && !teamSnapshots.items && !teamSnapshots.error && !selectedSource
  const valid = !nameIssue && !suggesting && !teamSourceLoading && (restore ? Boolean(team || snapshotName.trim())
    : diskValid && !loading && Boolean(selected && (!system || runtime)) &&
      (inheritSize || positiveInteger(cpu) && positiveInteger(memory)) &&
      (!system || memoryProfileMode !== kernelCowProfile || !kernelCowBlock) &&
      (system || (positiveInteger(storage) && positiveInteger(overlay) && (idlePolicy !== "enabled" || idleTimeout >= 60))))
  const formId = "new-machine-form"
  const uncertain = Boolean(retry)

  async function suggest(previous: string) {
    suggestion.current?.abort()
    const controller = new AbortController()
    suggestion.current = controller
    setSuggesting(true)
    setSuggestionError(undefined)
    try {
      const result = fixtureScene
        ? { name: suggestMachineName([previous, ...(machines ?? []).map(machine => machine.name)]) }
        : await api.get<{ name: string }>("machines/suggest-name?previous=" + encodeURIComponent(previous), controller.signal)
      if (!controller.signal.aborted) setName(result.name)
    } catch (error) {
      if (!controller.signal.aborted) setSuggestionError(error)
    } finally {
      if (!controller.signal.aborted) setSuggesting(false)
    }
  }

  function request(): MachineRequest | undefined {
    if (!valid) return
    if (team) return { name, team_id: team.team_id }
    if (source === explicitSnapshot) return { name, from_snapshot: snapshotName.trim() }
    if (!selected) return
    const resources = inheritSize ? {} : { cpu_count: cpu, memory_mib: memory }
    const body: CreateMachine = {
      name,
      boot_mode: system ? "system" : "oci",
      template_id: selected.id,
      resources,
      start: dataDiskGiB ? false : start,
      owner_principal_id: owner || undefined,
      visibility: shared ? "shared" : undefined,
    }
    if (system && runtime) {
      if (isolated) body.isolated = true
      if (!delegatedOwner && selectedVolume) body.volume_attachments = [{ volume_id: selectedVolume.volume_id, mount_path: normalizedVolumePath, mode: volumeReadOnly ? "ro" : "rw" }]
      else if (automatic) body.placement = { mode: "auto" }
      else {
        body.runtime_instance_id = runtime.runtime_instance_id
        if (runtime.worker_id && runtime.worker_id !== "local-worker") body.placement = { mode: "pinned", worker_id: runtime.worker_id }
      }
      const mode = networkModes.find(item => item.value === networkMode)?.value
      if (network || mode) body.network = { network_id: network || undefined, mode }
      if (growth && growthSupported) body.live_compute_growth = true
      if (advanced && coldStart && body.start) body.cold_start = true
      if (memoryProfileMode !== "auto") body.memory_fork_profile = memoryProfileMode
    } else {
      body.resources = { ...resources, storage_gib: storage, overlay_gib: overlay }
      if (idlePolicy !== "default") body.idle_policy = { enabled: idlePolicy === "enabled", timeout_seconds: idleTimeout }
    }
    return body
  }

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (inFlight.current || receipt || diskSetup) return
    const body = retry?.body ?? request()
    const diskGiB = retry?.diskGiB ?? dataDiskGiB
    const mountPath = retry?.mountPath ?? normalizedVolumePath
    if (!body) return
    setBusy(true)
    inFlight.current = true
    setIssue(undefined)
    const controller = diskGiB ? new AbortController() : undefined
    setupController.current = controller
    if (controller) setDiskSetup({ step: "machine" })
    let accepted: Operation | undefined
    try {
      accepted = await actions.mutate<Operation>("machines", body)
      setRetry(undefined)
      if (controller) {
        await provisionDataDisk(accepted, diskGiB, mountPath, start, actions, setDiskSetup, controller.signal)
      } else setReceipt(accepted)
    } catch (error) {
      setIssue(error)
      // A follow-up failure must keep the created machine and its operation links.
      if (accepted) return
      setDiskSetup(undefined)
      const detail = error instanceof PlatformError ? error.detail : undefined
      const unconfirmed = !(error instanceof PlatformError) || error.status >= 500 || error.status === 408 ||
        detail?.effect === "unknown" || detail?.effect === "partial" || detail?.effect === "applied" ||
        detail?.retry === "verify_original_intent" || Boolean(detail?.operation_id)
      setRetry(unconfirmed ? { body, diskGiB, mountPath } : undefined)
    } finally {
      inFlight.current = false
      setBusy(false)
    }
  }

  if (complete) return null

  const diskSteps = {
    machine: t("Creating machine", "正在创建机器"),
    volume: t(`Creating ${selectedDiskGiB} GiB data disk`, `正在创建 ${selectedDiskGiB} GiB 数据盘`),
    attach: t("Attaching data disk", "正在连接数据盘"),
    start: t("Starting machine", "正在启动机器"),
    done: start ? t("Machine started with its data disk attached.", "机器已启动，数据盘已连接。")
      : t("Data disk attached. Machine is stopped.", "数据盘已连接，机器已停止。"),
  }
  return <Modal open onOpenChange={open => { if (!open && !busy) close() }} title={t("New machine", "新建机器")} busy={busy} className={styles.createModal}
    footer={current || diskSetup ? <Button variant="secondary" onClick={close} disabled={busy}>{t("Done", "完成")}</Button> : <>
      <Button variant="ghost" onClick={close} disabled={busy}>{t("Cancel", "取消")}</Button>
      <Button variant="primary" type="submit" form={formId} disabled={(!valid && !retry) || busy}>
        {busy ? t("Creating…", "正在创建…") : uncertain ? t("Check original request", "核对原请求") : t("Create", "创建")}
      </Button>
    </>}>
    {diskSetup ? <div className={styles.createForm}>
      <p role="status">{issue ? t("Setup needs attention", "设置需要处理") + " · " : ""}{diskSteps[diskSetup.step]}</p>
      {busy && <small>{t("Keep this tab open until setup finishes.", "请保持此标签页打开，直到设置完成。")}</small>}
      <Callout error={issue} />
      <div className={styles.createLinks}>
        {diskSetup.machineID && <a href={"#/machines/" + segment(diskSetup.machineID)} target={busy ? "_blank" : undefined} rel="noreferrer">{t("View machine", "查看机器")}</a>}
        {Boolean(issue) && diskSetup.volumeID && <a href="#/volumes">{t("View volumes", "查看数据卷")}</a>}
        {(advanced || Boolean(issue)) && diskSetup.operationID && diskSetup.operationID !== issueDetail?.operation_id &&
          <a href={"#/operations/" + segment(diskSetup.operationID)} target={busy ? "_blank" : undefined} rel="noreferrer">{t("View operation", "查看操作")}</a>}
      </div>
    </div> : current ? <div className={styles.createForm} role="status">
      <StatusBadge value={current.state} />
      <p>{current.state === "failed" || current.state === "cancelled" || current.state === "recovery_required" ||
        current.effect === "partial" || current.effect === "unknown"
        ? (isRetrievalOp ? t("Snapshot retrieval needs attention.", "快照取回需要处理。") : t("Creation needs attention.", "创建过程需要处理。"))
        : isRetrievalOp
          ? (current.state === "succeeded"
            ? t("Archived snapshot retrieved. You can now continue creating the machine.", "归档快照已取回，现在可以继续创建机器。")
            : t("Retrieving archived snapshot…", "正在取回归档快照…"))
          : t("Creating machine…", "正在创建机器…")}</p>
      {current.effect !== "none" && current.effect !== "applied" && <p>{t("Effect", "影响")} {label(current.effect)}</p>}
      {current.error && <div role="alert"><p>{friendlyText(current.error.message ?? current.error.code)}</p>{current.error.retry && <p>{t("Retry", "重试")} {label(current.error.retry)}</p>}</div>}
      <Callout error={observation.error} />
      <div className={styles.createLinks}>
        {advanced && <a href={"#/operations/" + segment(current.operation_id)}>{t("View operation", "查看操作")}</a>}
        {isRetrievalOp && current.state === "succeeded" && <Button variant="primary" onClick={() => { setRetry(undefined); setIssue(undefined); setReceipt(undefined) }}>{t("Continue creating machine", "继续创建机器")}</Button>}
        {current.state === "failed" && current.effect === "none" && <Button variant="secondary" onClick={() => { setRetry(undefined); setIssue(undefined); setReceipt(undefined) }}>{t("Edit request", "编辑请求")}</Button>}
      </div>
    </div> : <form id={formId} className={styles.createForm} onSubmit={submit}>
      <label className={styles.field}><span>{t("Name", "名称")}</span>
        <div className={styles.nameField}>
          <input autoFocus value={name} placeholder="my-machine" autoComplete="off" aria-invalid={Boolean(name && nameIssue)}
            aria-describedby={name && nameIssue ? "machine-name-error" : undefined} disabled={busy || uncertain}
            onChange={event => { suggestion.current?.abort(); setSuggestionError(undefined); setSuggesting(false); setName(event.target.value) }} />
          <button type="button" aria-label={t("Suggest a name", "随机命名")} title={t("Suggest a name", "随机命名")} disabled={busy || uncertain || suggesting} onClick={() => void suggest(name)}>
            <RefreshCw size={14} className={suggesting ? styles.spinning : undefined} />
          </button>
        </div>
        {suggestionError ? <Callout error={suggestionError} /> : null}
        {name && nameIssue && <span className={styles.fieldError} id="machine-name-error">{nameIssue}</span>}
      </label>

      {!preview && !restore && identity?.organization_id && <>
        {canDelegate && <label className={styles.field}><span>{t("Machine owner", "机器所有者")}</span>
          <select value={owner} onChange={event => { setOwner(event.target.value); if (event.target.value) { setShared(false); setDiskChoice("0") } }} disabled={busy || uncertain}>
            <option value="">{t("Me", "我")}</option>
            {members.items?.filter(member => member.principal_id !== identity.principal_id).map(member =>
              <option key={member.principal_id} value={member.principal_id}>{member.username}</option>)}
          </select>
          <Callout error={members.error} />
        </label>}
        <label className={styles.checkbox}><input type="checkbox" checked={shared} disabled={busy || uncertain || !!owner}
          onChange={event => setShared(event.target.checked)} /> {t("Share with the organization", "与组织共享")}</label>
      </>}
      {preview ? <label className={styles.field}><span className={styles.fieldCaption}>{t("Region", "地区")} <CircleHelp size={12} aria-hidden="true" /></span>
        <select value={region} disabled={busy || uncertain} onChange={event => setRegion(event.target.value)}><option value="fra">{t("Frankfurt (fra)", "法兰克福 (fra)")}</option><option value="nyc">{t("New York (nyc)", "纽约 (nyc)")}</option></select>
      </label> : <label className={styles.field}><span>{t("Machine source", "机器来源")}</span>
        <select value={source} disabled={busy || uncertain} onChange={event => setSelectedSource(event.target.value)}>
          <option value="" disabled>{templates.items ? t("Select a template", "选择模板") : t("Loading templates…", "正在加载模板…")}</option>
          {defaults.map(item => <option key={item.team_id} value={teamSource(item.team_id)}>
            {item.team_name} · {item.snapshot_name}
          </option>)}
          <option value={explicitSnapshot}>{t("Named snapshot", "指定命名快照")}</option>
          {choices.map(item => <option key={item.id} value={item.id} disabled={item.system && !systemRuntimes.length}>{item.name} · v{item.version}{item.system ? t(" · System", " · 系统虚拟机") : ""}</option>)}
        </select>
        {!restore && templates.items && !templates.items.length && <small>{t("Register a template on the Templates page to create a machine.", "请先在模板页注册模板，再创建机器。")}</small>}
        {!restore && anySystem && !systemRuntimes.length && profiles.items && <small>{t("System templates require a verified runtime.", "系统模板需要已验证的运行时。")}</small>}
      </label>}

      {source === explicitSnapshot && <label className={styles.field}>
        <span>{t("Snapshot name or name@version", "快照名称或 名称@版本")}</span>
        <input value={snapshotName} onChange={event => setSnapshotName(event.target.value)} disabled={busy || uncertain} required />
      </label>}
      {!restore && <fieldset className={styles.sizes} disabled={busy || uncertain}>
        <legend>{t("Size", "规格")}</legend>
        {!preview && <button type="button" className={styles.textButton} aria-pressed={inheritSize}
          onClick={() => { setInheritSize(true); setCustom(false) }}>{t("Use organization default size", "使用组织默认规格")}</button>}
        <div className={styles.sizeOptions}>{presets.map(preset => <button type="button" key={`${preset.cpu}-${preset.memory}`}
          aria-pressed={!inheritSize && cpu === preset.cpu && memory === preset.memory}
          onClick={() => { setInheritSize(false); setCustom(false); setCPU(preset.cpu); setMemory(preset.memory) }}>
          <strong>{preset.cpu}</strong> vCPU · <strong>{preset.memory / 1024}</strong> GiB
        </button>)}</div>
        <button type="button" className={styles.textButton} aria-expanded={custom} onClick={() => { setInheritSize(false); setCustom(!custom) }}>{t("Custom size", "自定义规格")}</button>
        {!preview && !inheritSize && !custom && !presets.some(preset => preset.cpu === cpu && preset.memory === memory) &&
          <small>{cpu} vCPU · {memory} {t("MiB selected", "MiB 已选")}</small>}
      </fieldset>}

      {!restore && custom && <div className={styles.sizeOptions}>
        <label className={styles.field}><span>vCPUs</span><input type="number" value={cpu || ""} min={1} disabled={busy || uncertain} onChange={event => setCPU(Number(event.target.value))} /></label>
        <label className={styles.field}><span>{t("Memory (MiB)", "内存（MiB）")}</span><input type="number" value={memory || ""} min={1} disabled={busy || uncertain} onChange={event => setMemory(Number(event.target.value))} /></label>
      </div>}

      {system && <>
        <label className={styles.field}>
          <span>{t("Root disk size", "系统盘大小")}</span>
          <output>{selected.root_disk_bytes ? `${Number((selected.root_disk_bytes / 1024 ** 3).toFixed(2))} GiB · ` : ""}{t("Fixed by template", "由模板固定")}</output>
        </label>
        <label className={styles.field}><span>{t("Data disk", "数据盘")}</span>
          <select aria-label={t("Data disk", "数据盘")} value={effectiveDiskChoice} disabled={busy || uncertain || delegatedOwner} onChange={event => setDiskChoice(event.target.value)}>
            <option value="0">{t("None (root disk only)", "无（仅系统盘）")}</option>
            {independentVolumes.length > 0 && <option value="existing">{t("Use an existing disk", "使用已有数据盘")}</option>}
            {[10, 20, 40, 80].map(size => <option key={size} value={size}>{size} GiB</option>)}
            <option value="custom">{t("Custom", "自定义")}</option>
          </select>
          {delegatedOwner && <small>{t("Data disks cannot be created or attached during delegated machine creation for another member.", "为其他成员代建机器时，暂不支持同时创建或挂载数据盘。")}</small>}
        </label>
        {effectiveDiskChoice === "custom" && <label className={styles.field}><span id="custom-disk-label">{t("Data disk size (GiB)", "数据盘大小（GiB）")}</span>
          <input type="number" min={1} max={4096} step={1} required value={customDisk} placeholder="1–4096"
            aria-labelledby="custom-disk-label" aria-invalid={Boolean(customDisk) && !diskValid} aria-describedby={!diskValid && customDisk ? "data-disk-error" : undefined}
            disabled={busy || uncertain} onChange={event => setCustomDisk(event.target.value)} />
          {customDisk && !diskValid && <small className={styles.fieldError} id="data-disk-error">{t("Enter a whole number from 1 to 4096.", "请输入 1 到 4096 之间的整数。")}</small>}
        </label>}
        {effectiveDiskChoice === "existing" && <>
          <label className={styles.field}><span>{t("Existing data disk", "已有数据盘")}</span>
            <select value={volumeID} required disabled={busy || uncertain} onChange={event => { setVolumeID(event.target.value); setNetwork(""); setNetworkMode(""); setGrowth(false) }}>
              <option value="">{t("Select a disk", "选择数据盘")}</option>
              {independentVolumes.map(volume => <option key={volume.volume_id} value={volume.volume_id} disabled={inUse(volume)}>
                {volume.name}{inUse(volume) ? t(" (in use)", "（占用中）") : ""}
              </option>)}
            </select>
          </label>
          <label className={styles.checkbox}><input type="checkbox" checked={volumeReadOnly} disabled={busy || uncertain}
            onChange={event => setVolumeReadOnly(event.target.checked)} /> {t("Mount read-only", "只读挂载")}</label>
        </>}
        {effectiveDiskChoice !== "0" && <label className={styles.field}><span>{t("Mount directory", "挂载目录")}</span>
          <input value={volumePath} required placeholder="~/data" aria-invalid={Boolean(mountIssue)} disabled={busy || uncertain} onChange={event => setVolumePath(event.target.value)} />
          {mountIssue && <small className={styles.fieldError}>{mountIssue}</small>}
        </label>}
        {dataDiskGiB > 0 && <small>{t("On first start, the blank data disk is automatically formatted as ext4, mounted at this directory, and owned by pock.", "首次启动时，空白数据盘将自动格式化为 ext4、挂载到此目录并授权给 pock 用户。")}</small>}
      </>}

      {preview ? <>
        {system && <label className={styles.checkbox}><input type="checkbox" checked={isolated} disabled={busy || uncertain} onChange={event => setIsolated(event.target.checked)} /> {t("Isolated", "隔离环境")} <CircleHelp size={12} aria-hidden="true" /></label>}
        <label className={styles.field}><span className={styles.fieldCaption}>{t("Labels", "标签")} <CircleHelp size={12} aria-hidden="true" /></span><textarea value={labels} disabled={busy || uncertain} onChange={event => setLabels(event.target.value)} placeholder={"env=prod\nowner=ci"} rows={2} /></label>
      </> : selected && <div className={styles.advanced}>
        <label className={styles.checkbox}><input type="checkbox" checked={start} disabled={busy || uncertain} onChange={event => setStart(event.target.checked)} /> {t("Start after creation", "创建后启动")}</label>
        <details>
          <summary>{t("Advanced options", "高级选项")}</summary>
          <fieldset disabled={busy || uncertain} className={styles.advancedFields}>
            {system ? <>
              {systemRuntimes.length > 0 && <label className={styles.field}><span>{t("Placement / Runtime", "调度与运行时")}</span>
                <select aria-label={t("Runtime", "运行时")} value={automatic ? "" : runtime?.runtime_instance_id ?? ""} disabled={Boolean(selectedVolume)} onChange={event => { setRuntimeID(event.target.value); setNetwork(""); setNetworkMode(""); setGrowth(false) }}>
                  {hasWorkers && <option value="">{t("Automatic placement", "自动调度")}</option>}
                  {systemRuntimes.map((item, index) => <option key={item.runtime_instance_id} value={item.runtime_instance_id}>{runtimeOptionLabel(item, index, systemRuntimes)}</option>)}
                </select>
              </label>}
              <label className={styles.field}><span>{t("Memory fork engine", "内存派生引擎")}</span>
                <select aria-label={t("RAM profile", "内存配置")} aria-describedby={kernelCowBlock ? "kernel-cow-launch-reason" : undefined}
                  value={memoryProfileMode} onChange={event => setMemoryProfileMode(event.target.value as "auto" | MemoryForkProfile)}>
                  <option value="auto">{t("Auto", "自动")}</option>
                  <option value="native">{t("Native (standard host kernel)", "原生（标准主机内核）")}</option>
                  <option value={kernelCowProfile} disabled={Boolean(kernelCowBlock)}>{memoryForkProfileLabel(kernelCowProfile)}</option>
                </select>
                <small id="kernel-cow-launch-reason">{kernelCowBlock ? friendlyText(kernelCowBlock) : t("Auto uses a matching warm slot when available and prefers Kernel CoW for cold boots on supported Workers.", "自动模式优先使用匹配的预热实例；冷启动时优先在支持的工作节点上使用内核写时复制。")}</small>
              </label>
              {advanced && start && !dataDiskGiB && <label className={styles.checkbox}><input type="checkbox" checked={coldStart} onChange={event => setColdStart(event.target.checked)} />
                <span>{t("Force cold boot", "强制冷启动")}<small>{t("Skip the instant-start warm pool and boot a fresh VM from scratch.", "跳过预热池，从头启动新的虚拟机。")}</small></span>
              </label>}
              {Boolean(availableNetworks.length) && <>
                <label className={styles.field}><span>{t("Private network", "私有网络")}</span><select aria-label={t("Private network", "私有网络")} value={network} onChange={event => setNetwork(event.target.value)}>
                  <option value="">{t("Use configured default", "使用已配置的默认值")}</option>
                  {availableNetworks.map(item => <option key={item.network_id} value={item.network_id}>{hasOpaqueID(item.network_id) ? item.cidr : automatic ? item.network_id : `${item.network_id} · ${item.cidr}`}</option>)}
                </select></label>
                <label className={styles.field}><span>{t("Network mode", "网络模式")}</span><select aria-label={t("Network mode", "网络模式")} value={networkMode} onChange={event => setNetworkMode(event.target.value)}>
                  <option value="">{t("Use platform default", "使用平台默认值")}</option>
                  {networkModes.map(item => <option key={item.value} value={item.value}>{t(item.label)}</option>)}
                </select></label>
              </>}
              {growthSupported && <label className={styles.checkbox}><input type="checkbox" checked={growth} disabled={memoryProfileMode === kernelCowProfile} onChange={event => setGrowth(event.target.checked)} />
                <span>{t("Enable live CPU and RAM growth", "启用在线 CPU 和内存扩容")}<small>{memoryProfileMode === kernelCowProfile ? t("Switch Memory fork engine to Auto or Native to enable live growth.", "将内存派生引擎设为自动或原生，即可启用在线扩容。") : t("This profile disables full VM snapshots, hibernation, and live fork.", "此配置会禁用整机快照、休眠和在线派生。")}</small></span>
              </label>}
            </> : <>
              <div className={styles.sizeOptions}>
                <label className={styles.field}><span>{t("Storage (GiB)", "存储（GiB）")}</span><input type="number" min={1} value={storage || ""} onChange={event => setStorage(Number(event.target.value))} /></label>
                <label className={styles.field}><span>{t("Overlay (GiB)", "可写层（GiB）")}</span><input type="number" min={1} value={overlay || ""} onChange={event => setOverlay(Number(event.target.value))} /></label>
              </div>
              <label className={styles.field}><span>{t("Idle policy", "空闲策略")}</span><select value={idlePolicy} onChange={event => setIdlePolicy(event.target.value)}>
                <option value="default">{t("Use platform default", "使用平台默认值")}</option><option value="enabled">{t("Hibernate when idle", "空闲时休眠")}</option><option value="disabled">{t("Keep running", "保持运行")}</option>
              </select></label>
              {idlePolicy === "enabled" && <label className={styles.field}><span>{t("Idle timeout (seconds)", "空闲超时（秒）")}</span>
                <input type="number" min={60} value={idleTimeout || ""} onChange={event => setIdleTimeout(Number(event.target.value))} />
              </label>}
            </>}
          </fieldset>
        </details>
      </div>}
      {uncertain && <p>{t("Check the original request to recover its receipt.", "核对原请求以获取操作回执。")}{advanced && operationID && <> <a href={"#/operations/" + segment(operationID)}>{t("View operation", "查看操作")}</a></>}
        {observation.data?.machine_id && <> <a href={"#/machines/" + segment(observation.data.machine_id)}>{t("View machine", "查看机器")}</a></>}
      </p>}
      {!preview && <><Callout error={templates.error} /><Callout error={profiles.error} /><Callout error={networks.error} /></>}
      <Callout error={issue} />
    </form>}
  </Modal>
}
