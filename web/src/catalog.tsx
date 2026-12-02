import { t } from "./i18n"
import { hasOpaqueID } from "./display"
import { useEffect, useRef, useState } from "react"
import type { FormEvent } from "react"
import * as Dropdown from "@radix-ui/react-dropdown-menu"
import { PlatformError } from "../../sdk/typescript/src/index"
import type { Machine, Service, Task } from "../../sdk/typescript/src/index"
import type { SnapshotRecord } from "../../sdk/typescript/src/snapshot-versions"
import { ArrowUpRight, Check, Globe2, Layers3, MapPin, Plus, Search, Upload, Zap } from "lucide-react"
import { api, collection, fixtureScene, segment, useCollection } from "./api"
import { bundleBound, Callout, fullStateBlock, label, machinePowerState, time, useRemote } from "./common"
import { capabilityReason, fileDigest, Services, ServiceStatus, Snapshots, Tasks } from "./machine"
import { machineHref } from "./routes"
import { DocumentationLink } from "./features/catalog/DocumentationLink"
import { rememberManagedSnapshot } from "./features/operations/OperationResults"
import { Button, EmptyState, Modal, PageHeader, StatusBadge } from "./ui"
import styles from "./features/catalog/catalog.module.css"
import type { Actions } from "./main"

type PageName = "snapshots" | "tasks" | "networking"
type CatalogContext = { machines?: Machine[]; actions: Actions; revision: number }
type Row =
  | { kind: "task"; id: string; machine: string; task: Task }
  | { kind: "service"; id: string; machine: string; service: Service }

async function readRows(page: "tasks" | "networking", id: string, signal: AbortSignal): Promise<Row[]> {
  const path = "machines/" + segment(id)
  if (page === "tasks") {
    const tasks = await collection<Task>(path + "/tasks", signal)
    return tasks.flatMap(task => {
      const key = task.task_id ?? task.id
      return key ? [{ kind: "task", id: key, machine: id, task }] : []
    })
  }
  const services = await collection<Service>(path + "/services", signal)
  return services.map(service => ({ kind: "service", id: service.service_id, machine: id, service }))
}

export function Catalog({ page, ...context }: CatalogContext & { page: PageName }) {
  if (page === "snapshots") return <SnapshotCatalog {...context} />
  return <MachineCatalog page={page} {...context} />
}

function SnapshotCatalog({ machines, actions, revision }: CatalogContext) {
  const [create, setCreate] = useState(fixtureScene === "16")
  const [state, setState] = useState("all")
  const [query, setQuery] = useState("")
  const [search, setSearch] = useState(false)
  const [region, setRegion] = useState("fra")
  const regionName = region === "fra" ? t("Frankfurt", "法兰克福") : t("New York", "纽约")
  const snapshots = useCollection<SnapshotRecord>("snapshots", revision)
  const current = (snapshots.items ?? []).filter(item =>
    (state === "all" || (item.residency === "remote" ? "archived" : item.state) === state) &&
    `${item.snapshot_version?.name ?? ""} ${item.label ?? ""} ${item.snapshot_id} ${item.source_machine_id ?? ""}`.toLowerCase().includes(query.trim().toLowerCase())
  )
  function showImport() {
    actions.dialog({
      title: t("Import snapshot", "导入快照"),
      fields: [{ name: "archive", label: t("Snapshot archive", "快照归档文件"), type: "file", required: true }],
      act: async form => {
        const file = form.get("archive")
        if (!(file instanceof File) || !file.size) throw new Error(t("Choose a snapshot archive.", "请选择快照归档文件。"))
        const sha256 = await fileDigest(file)
        return actions.tracked(intent => api.upload("snapshots/import", file, { method: "POST", sha256, intent }),
          { key: "snapshot-import:" + sha256 })
      },
    })
  }
  const demo = fixtureScene === "05" || fixtureScene === "16"
  const statuses = Array.from(new Set(["all", "ready", "pending", "failed", "archived", ...(snapshots.items ?? []).map(item => item.state)]))
  return <>
    <PageHeader title={t("Snapshots", "快照")} icon={<Layers3 />} description={demo ? t("Versioned, reusable images captured from your machines. Launch new machines from one in seconds.", "保存机器镜像版本，快速启动新机器。") : t("Capture machine state and restore workspaces from saved snapshots.", "保存机器状态，随时从快照恢复工作区。")} className={`${styles.stackedHeading} ${styles.snapshotHeading}`}
      actions={<><Button className={styles.neutralPrimary} variant="primary" onClick={() => setCreate(true)} disabled={!machines?.length}><Plus size={15} /> {t("New snapshot", "新建快照")}</Button>
        {!demo && <Button onClick={showImport}><Upload size={15} /> {t("Import", "导入")}</Button>}<DocumentationLink /></>} />
    <div className={styles.toolbar}>
      <div className={styles.segments} aria-label={t("Snapshot status", "快照状态")}>
        {statuses.map(value => <button type="button" key={value} aria-pressed={value === state} onClick={() => setState(value)}>{value === "all" ? t("All", "全部") : value === "archived" ? t("Archived", "已归档") : label(value)}</button>)}
      </div>
      <div className={styles.actions}>
        {demo && <Dropdown.Root modal={false}>
          <Dropdown.Trigger asChild><Button variant="secondary" size="icon" className={styles.regionTrigger}
            aria-label={t("Filter by region", "按地区筛选")}><MapPin size={15} /></Button></Dropdown.Trigger>
          <Dropdown.Portal><Dropdown.Content className={styles.regionMenu} align="end" sideOffset={5}>
            <Dropdown.RadioGroup value={region} onValueChange={setRegion}>
              {[["fra", t("Frankfurt", "法兰克福")], ["nyc", t("New York", "纽约")]].map(([value, title]) =>
                <Dropdown.RadioItem key={value} value={value}>{title}<Dropdown.ItemIndicator><Check size={14} /></Dropdown.ItemIndicator></Dropdown.RadioItem>)}
            </Dropdown.RadioGroup>
          </Dropdown.Content></Dropdown.Portal>
        </Dropdown.Root>}
        <Button variant="secondary" size="icon" aria-label={t("Search snapshots", "搜索快照")} aria-expanded={search} onClick={() => setSearch(!search)}><Search size={15} /></Button>
      </div>
    </div>
    {search && <div className={styles.search}><Search size={15} /><input aria-label={t("Find snapshots", "查找快照")} placeholder={t("Search snapshots…", "搜索快照…")} autoFocus
      value={query} onChange={event => setQuery(event.target.value)} onKeyDown={event => { if (event.key === "Escape") setSearch(false) }} /></div>}
    <Callout error={snapshots.error} />
    {!snapshots.items && !snapshots.error && <div className={styles.skeleton} role="status" aria-label={t("Loading snapshots", "正在加载快照")} />}
    {snapshots.items && !current.length && <EmptyState icon={<Layers3 size={18} />}
      title={demo ? t(`No snapshots in ${regionName}`, `${regionName}暂无快照`)
        : query || state !== "all" ? t("No matching snapshots", "未找到匹配的快照") : t("No snapshots yet", "暂无快照")}
      description={query || state !== "all" ? t("Change your search or status filter.", "请更改搜索条件或状态筛选。")
        : t("Create a snapshot to save a machine at a point in time.", "创建快照，即可保存机器的当前状态。")} />}
    {current.length > 0 && <Snapshots directory items={current} machines={machines} actions={actions} revision={revision} />}
    {create && <NewSnapshot machines={machines ?? []} actions={actions} close={() => setCreate(false)} />}
  </>
}

function NewSnapshot({ machines, actions, close }: { machines: Machine[]; actions: Actions; close: () => void }) {
  const [source, setSource] = useState("")
  const [name, setName] = useState("")
  const [mode, setMode] = useState("")
  const [staged, setStaged] = useState(false)
  const [managedAutomations, setManagedAutomations] = useState(false)
  const control = useRemote<{ principal?: { scope?: { access?: string; machine_id?: string } } }>("control", 0)
  const scope = control.data?.principal?.scope
  const named = scope?.access === "manage" && !scope.machine_id
  const [busy, setBusy] = useState(false)
  const inFlight = useRef(false)
  const [error, setError] = useState<unknown>()
  const machine = machines.find(machine => machine.machine_id === source)
  const can = {
    clone: machine && !capabilityReason(machine, "clean_checkpoint"),
    recovery: machine && !capabilityReason(machine, "active_recovery"),
    vm: machine && bundleBound(machine) && !fullStateBlock(machine, "state.checkpoint"),
  }
  const options = [
    { value: "clone", label: t("Clean snapshot", "干净快照"), available: can.clone },
    { value: "recovery", label: t("Recovery snapshot", "恢复快照"), available: can.recovery },
    { value: "vm", label: t("VM checkpoint", "虚拟机检查点"), available: can.vm },
  ].filter(option => option.available)
  const running = machine && machinePowerState(machine) === "running"
  const selected = options.some(option => option.value === mode) ? mode : options[0]?.value
  const validName = !named || /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/.test(name)
  const managedUnavailable = managedAutomations && (selected !== "vm" || !running)
  const original = error instanceof PlatformError && error.effect === "unknown" ? error.operationId : undefined
  const capture = Boolean(name.trim() && validName && selected && machine && !machine.operation_id && !managedUnavailable && !original)

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (inFlight.current || !capture || !machine) return
    inFlight.current = true
    setBusy(true)
    setError(undefined)
    try {
      const operation = await actions.mutate(`machines/${segment(machine.machine_id)}/snapshots`, {
        label: name.trim(),
        ...(named ? { name, staged } : {}),
        ...(selected === "vm" ? { capture_mode: "vm", ...(managedAutomations ? { managed_automations: true } : {}) } : { purpose: selected }),
        expected_generation: machine.binding_generation,
      }, { revision: machine.revision })
      if (managedAutomations) rememberManagedSnapshot(operation)
      close()
    } catch (reason) {
      setError(reason)
    } finally {
      inFlight.current = false
      setBusy(false)
    }
  }

  return <Modal open busy={busy} onOpenChange={open => { if (!open) close() }} title={t("New snapshot", "新建快照")} className={styles.smallModal}
    description={t("Capture a machine’s current state as a reusable snapshot.", "将机器的当前状态保存为可重复使用的快照。")}
    footer={<><Button variant="ghost" onClick={close} disabled={busy}>{t("Cancel", "取消")}</Button>
      <Button variant="primary" type="submit" form="capture-snapshot" disabled={busy || !capture}>{busy ? t("Capturing…", "正在创建快照…") : t("Capture", "创建快照")}</Button></>}>
    <form id="capture-snapshot" className={styles.form} onSubmit={submit}>
      <label>{t("Machine", "机器")}<select aria-label={t("Machine", "机器")} value={source} disabled={busy} onChange={event => {
        setSource(event.target.value)
        setMode("")
        setManagedAutomations(false)
      }}>
        <option value="">{t("Select a machine…", "选择机器…")}</option>
        {machines.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
      </select></label>
      <label>{t("Snapshot name", "快照名称")}<input value={name} placeholder={t("e.g. base-image", "例如 base-image")} disabled={busy} aria-invalid={!validName} onChange={event => setName(event.target.value)} /></label>
      {named && <label><input type="checkbox" checked={staged} disabled={busy} onChange={event => setStaged(event.target.checked)} /> {t("Keep the current version", "保留当前版本")}</label>}
      {options.length > 1 && <label>{t("Capture type", "快照类型")}<select aria-label={t("Capture type", "快照类型")} value={selected} disabled={busy} onChange={event => {
        setMode(event.target.value)
        setManagedAutomations(false)
      }}>
        {options.map(item => <option key={item.value} value={item.value}>{item.label}</option>)}
      </select></label>}
      {selected === "vm" && <>
        <p>{t("Capture RAM and supported disks for a System machine.", "保存系统虚拟机的内存和支持的磁盘。")}</p>
        {(running || managedAutomations) && <label><input type="checkbox" checked={managedAutomations} disabled={busy} onChange={event => setManagedAutomations(event.target.checked)} /> {t("Restore Automation jobs paused", "恢复后暂停自动化任务")}</label>}
      </>}
      {machine && !options.length && <p role="status">{t("No capture mode is available for this machine.", "这台机器当前无法创建快照。")}</p>}
      {managedUnavailable && <p role="status">{t("Managed Automation capture requires an available VM checkpoint on a running machine.", "要保存自动化任务，请选择运行中且支持虚拟机检查点的机器。")}</p>}
      {machine?.operation_id && <p role="status">{t("Wait for the active machine operation to finish.", "请等待机器的当前操作完成。")}</p>}
      <Callout error={error} onFollowOperation={close} />
    </form>
  </Modal>
}

function MachineCatalog({ page, machines, actions, revision }: CatalogContext & { page: "tasks" | "networking" }) {
  const [selected, setSelected] = useState("")
  const [list, setList] = useState<{ key: string; rows: Row[]; errors: { id: string; error: unknown }[] }>()
  const machine = machines?.find(item => item.machine_id === selected)
  const keys = machines ? JSON.stringify(machines.map(item => item.machine_id)) : undefined
  const key = keys && JSON.stringify([page, keys])
  const loaded = list?.key === key ? list : undefined
  const taskPage = page === "tasks"
  const automationPreview = taskPage && fixtureScene === "07"
  const machineNames = new Map(machines?.map(item => [item.machine_id, item]))

  useEffect(() => {
    if (!keys || !key || machine) return
    const ids: string[] = JSON.parse(keys)
    const abort = new AbortController()
    async function load() {
      const rows: Row[] = []
      const errors: { id: string; error: unknown }[] = []
      for (let i = 0; i < ids.length && !abort.signal.aborted; i += 5) {
        const batch = ids.slice(i, i + 5)
        const results = await Promise.allSettled(batch.map(id => readRows(page, id, abort.signal)))
        results.forEach((result, j) => {
          if (result.status === "fulfilled") rows.push(...result.value)
          else errors.push({ id: batch[j], error: result.reason })
        })
      }
      if (!abort.signal.aborted) setList({ key: key!, rows, errors })
    }
    void load()
    return () => abort.abort()
  }, [keys, key, page, machine?.machine_id, revision])

  return <>
    <PageHeader title={taskPage ? (fixtureScene ? t("Automations", "自动化") : t("Tasks", "任务")) : t("Services", "服务")} icon={taskPage ? <Zap /> : <Globe2 />}
      description={automationPreview ? t("Scripts running on your machines, driven by schedules and events.", "按计划或事件在机器上执行脚本。")
        : taskPage ? t("View persistent guest tasks and their execution status.", "查看虚拟机中的常驻任务及其运行状态。") : t("Manage published guest ports and connection details.", "管理已发布的端口和连接信息。")}
      actions={<>{machines?.length && !automationPreview ? <select className={styles.scope} aria-label={t("Machine scope", "机器范围")} value={machine?.machine_id ?? ""} onChange={event => setSelected(event.target.value)}>
        <option value="">{t("All machines", "全部机器")}</option>
        {machines.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
      </select> : null}<DocumentationLink /></>} />
    {machine ? taskPage ? <Tasks key={machine.machine_id} machine={machine} actions={actions} revision={revision} />
      : <Services key={machine.machine_id} machine={machine} actions={actions} revision={revision} />
      : <>
        {loaded?.errors.map(({ id, error }) => <div key={id} className={styles.aggregateError}>
          <strong>{machineNames.get(id)?.name ?? t("Deleted machine", "已删除机器")}</strong><Callout error={error} />
        </div>)}
        {!loaded && machines && <div className={styles.skeleton} role="status" aria-label={taskPage ? t("Loading tasks", "正在加载任务") : t("Loading services", "正在加载服务")} />}
        {loaded && !loaded.rows.length && !loaded.errors.length && <section className={[styles.featurePanel, automationPreview && styles.automationPanel].filter(Boolean).join(" ")}>
          <div>
            {automationPreview && <span className={styles.panelKicker}>{t("Defined in code", "通过代码配置")}</span>}
            <h2>{automationPreview ? t("No automations yet", "暂无自动化任务") : taskPage ? t("No persistent tasks yet", "暂无常驻任务") : t("No published services yet", "暂无已发布的服务")}</h2>
            <p>{automationPreview ? t("Scheduled scripts and their execution history appear after you register a schedule or trigger.", "添加计划或触发器后，即可在此查看脚本和运行记录。")
              : taskPage ? t("Choose a machine to start a task and inspect its output.", "选择一台机器以启动任务并查看输出。") : t("Choose a machine to publish a guest port.", "选择一台机器以发布服务端口。")}</p>
            {automationPreview && <DocumentationLink />}
            {machines?.length === 0 && <a href="#/machines">{t("View machines", "查看机器")} <ArrowUpRight size={13} /></a>}
          </div>
        </section>}
        {loaded && loaded.rows.length > 0 && <div className={styles.tableFrame}><table className={styles.table}>
          <thead><tr>{(taskPage ? [t("Task", "任务"), t("Machine", "机器"), t("State", "状态"), t("Last observation", "最近采样"), t("Actions", "操作")] :
            [t("Service", "服务"), t("Machine", "机器"), t("Configuration", "配置"), t("Observation", "观测状态"), t("Endpoint", "端点"), t("Actions", "操作")]).map(heading => <th key={heading} scope="col">{heading}</th>)}</tr></thead>
          <tbody>{loaded.rows.map((row, index) => {
            const target = machineNames.get(row.machine)
            const href = machineHref(row.machine, row.kind === "task" ? "tasks" : "networking")
            return <tr key={row.machine + "/" + row.id}>
              <td><a href={href}>{row.kind === "task" ? t(`Task ${index + 1}`, `任务 ${index + 1}`) : row.service.name}</a></td>
              <td title={row.machine}>{target?.name ?? t("Deleted machine", "已删除机器")}</td>
              {row.kind === "task" ? <><td><StatusBadge value={row.task.state} /></td><td>{time(row.task.observed_at)}</td></> : <>
                <td><StatusBadge value={row.service.enabled === false ? "disabled" : "enabled"} /></td>
                <td><ServiceStatus item={row.service} machine={target} /></td>
                <td><code>{row.service.public_host && !hasOpaqueID(row.service.public_host) ? row.service.public_host : row.service.protocol} → :{row.service.guest_port}</code></td>
              </>}
              <td><a href={href}>{row.kind === "task" ? t("View tasks", "查看任务") : t("Manage", "管理")} <ArrowUpRight size={13} /></a></td>
            </tr>
          })}</tbody>
        </table></div>}
      </>}
    {loaded?.errors.length ? <Button className={styles.retry} onClick={actions.refresh}>{t("Retry directory", "重新加载列表")}</Button> : null}
  </>
}
