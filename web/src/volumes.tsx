import { t } from "./i18n"
import { hasOpaqueID, runtimeOptionLabel } from "./display"
import { useRef, useState } from "react"
import type { FormEvent } from "react"
import { HardDrive, Plus } from "lucide-react"
import type { Machine, RuntimeProfile, Volume, VolumeAttachment } from "../../sdk/typescript/src/index"
import { fixtureScene, segment, useCollection } from "./api"
import { api, Callout, machinePowerState, num, Section, State, str, useRemote } from "./common"
import { DocumentationLink } from "./features/catalog/DocumentationLink"
import { Button, EmptyState, Modal, PageHeader } from "./ui"
import styles from "./features/catalog/catalog.module.css"
import type { Actions } from "./main"

const capacityMiB = 1024 * 1024
const capacityGiB = 1024 * capacityMiB
const size = (bytes: number | undefined) => bytes === undefined ? "—"
  : bytes >= capacityGiB ? `${(bytes / capacityGiB).toLocaleString()} GiB` : `${(bytes / capacityMiB).toLocaleString()} MiB`

export function VolumeCatalog({ machines, actions, revision }: {
  machines?: Machine[]
  actions: Actions
  revision: number
}) {
  const [selected, select] = useState("")
  const [creating, setCreating] = useState(fixtureScene === "17")
  const demo = fixtureScene === "06" || fixtureScene === "17"
  const [region, setRegion] = useState("fra")
  const regionName = region === "fra" ? t("Frankfurt", "法兰克福") : t("New York", "纽约")
  const [consumer, setConsumer] = useState("")
  const catalog = useCollection<Volume>("volumes", revision)
  const profiles = useCollection<RuntimeProfile>("runtime-profiles", revision)
  const path = selected ? "volumes/" + segment(selected) : ""
  const details = useRemote<Volume>(path, revision)
  const current = details.data
  const snapshots = current?.snapshots ?? []
  const runtimeProfiles = profiles.items?.filter(item => item.status === "registered") ?? []
  const eligible = machines?.filter(machine => machine.boot_mode === "system" && machine.binding?.runtime_instance_id) ?? []
  const machine = eligible.find(item => item.machine_id === consumer)
  const machinePath = machine ? "machines/" + segment(machine.machine_id) : ""
  const leases = useCollection<VolumeAttachment & { volume_id: string }>(machine ? machinePath + "/volume-attachments" : "", revision)
  const power = machine ? machinePowerState(machine) : ""
  const running = power === "running"
  const actionable = Boolean(machine && (power === "stopped" || power === "running") && !machine.operation_id)

  const attach = (selectedVolume: Volume) => {
    if (!machine || !actionable) return
    const attachments = (selectedVolume.snapshots ?? []).map(snapshot => ({ value: snapshot.snapshot_id, label: t(`Snapshot · v${snapshot.source_revision}`, `快照 · v${snapshot.source_revision}`) }))
    actions.dialog({
      title: running ? t("Live hot-attach volume", "在线热挂载数据卷") : t("Attach volume", "挂载数据卷"),
      description: running
        ? t("Attaches immediately to the running machine with zero downtime. Specify a mount directory to auto-format (blank disk) and mount inside the guest.", "立即热挂载到运行中的机器，无需重启；填写挂载目录将自动格式化（空白盘）并挂载到虚拟机内。")
        : t("Attaches on the next start. Specify a mount directory to auto-format (blank disk) and mount inside the guest.", "下次启动时自动连接；填写挂载目录将在启动时自动格式化（空白盘）并挂载。"),
      fields: [
        { name: "mount_path", label: t("Mount directory (optional)", "挂载目录（可选）"), value: "~/data", placeholder: "~/data" },
        { name: "device", label: t("Device slot", "设备槽位"), value: "auto", required: true },
        { name: "snapshot", label: t("Access", "访问模式"), value: "", options: [{ value: "", label: t("Writable head", "当前可写版本") }, ...attachments] },
      ],
      act: async form => {
        const [volume, target] = await Promise.all([api.getVolume(selectedVolume.volume_id), api.getMachine(machine.machine_id)])
        const targetPower = machinePowerState(target)
        if ((targetPower !== "stopped" && targetPower !== "running") || target.operation_id || target.binding?.runtime_instance_id !== volume.runtime_instance_id) {
          throw new Error(t("The machine no longer has an available attachment slot on this worker.", "这台机器在当前工作节点上已没有可用的挂载位置。"))
        }
        const snapshot = str(form, "snapshot")
        const mountPath = str(form, "mount_path").trim()
        return actions.mutate(machinePath + "/volume-attachments", {
          volume_id: volume.volume_id, device_key: str(form, "device") || "auto", mode: snapshot ? "ro" : "rw",
          ...(mountPath ? { mount_path: mountPath } : {}),
          ...(snapshot ? { snapshot_id: snapshot } : {}),
          expected_volume_revision: volume.revision, expected_generation: target.binding_generation,
        }, { revision: target.revision })
      },
    })
  }

  return <>
    <PageHeader title={t("Volumes", "数据卷")} icon={<HardDrive />} description={t("Attach persistent storage to machines on its owning Worker.", "将持久化数据卷挂载到同一工作节点上的机器。")} className={styles.stackedHeading}
      actions={<><Button variant="primary" onClick={() => setCreating(true)} disabled={!runtimeProfiles.length && !demo}><Plus size={15} /> {t("New volume", "新建数据卷")}</Button><DocumentationLink icon={false} /></>} />
    <Callout error={profiles.error} />
    <Callout error={catalog.error} />
    {!demo && profiles.items && !runtimeProfiles.length && <p role="status">{t("Creating volumes requires a registered worker.", "请先注册工作节点，再创建数据卷。")}</p>}
    {demo && <div className={styles.toolbar}><div className={styles.actions}><select className={styles.regionSelect} aria-label={t("Region", "地区")} value={region} onChange={event => setRegion(event.target.value)}>
      <option value="fra">{t("Frankfurt", "法兰克福")}</option><option value="nyc">{t("New York", "纽约")}</option>
    </select></div></div>}
    {!catalog.items && !catalog.error && <div className={styles.skeleton} role="status" aria-label={t("Loading volumes", "正在加载数据卷")} />}
    {catalog.items?.length === 0 && <EmptyState icon={<HardDrive size={18} />}
      title={demo ? t(`No volumes in ${regionName}`, `${regionName}暂无数据卷`) : t("No volumes yet", "暂无数据卷")}
      description={t("Create a volume for files that should persist across machine restarts.", "创建数据卷，即可在机器重启后保留文件。")} />}
    {!!catalog.items?.length && <div className={styles.tableFrame}><table className={styles.table}>
      <thead><tr>{[t("Volume", "数据卷"), t("State", "状态"), t("Capacity", "容量"), t("Worker", "工作节点"), t("Actions", "操作")].map(column => <th scope="col" key={column}>{column}</th>)}</tr></thead>
      <tbody>{catalog.items.map(volume => <tr key={volume.volume_id}>
        <td><strong>{volume.name}</strong></td>
        <td><State value={volume.state} /></td><td>{size(volume.capacity_bytes)}</td><td><span>{volume.worker_id && !hasOpaqueID(volume.worker_id) ? volume.worker_id : t("Worker", "工作节点")}</span></td>
        <td><Button size="sm" variant="secondary" aria-expanded={selected === volume.volume_id}
          onClick={() => select(selected === volume.volume_id ? "" : volume.volume_id)}>{t("Details", "详情")}</Button></td>
      </tr>)}</tbody>
    </table></div>}
    <Callout error={details.error} />
    {path && !current && !details.error && <div className={styles.skeleton} role="status" aria-label={t("Loading volume details", "正在加载数据卷详情")} />}
    {current && <Section title={current.name} actions={<>
      <button disabled={current.state !== "available"} onClick={() => actions.dialog({
        title: t("Grow volume", "数据卷扩容"),
        description: t("Expands the block device. Resize the filesystem inside the Guest afterward.", "扩容块设备后，请在虚拟机内调整文件系统大小。"),
        fields: [{ name: "capacity", label: t("New capacity (MiB)", "新容量（MiB）"), type: "number",
          min: Math.floor(current.capacity_bytes / capacityMiB) + 1, required: true }],
        act: form => actions.mutate(path, { capacity_bytes: num(form, "capacity") * capacityMiB }, { method: "PATCH", revision: current.revision }),
      })}>{t("Grow", "扩容")}</button>
      <button disabled={current.state !== "available"} onClick={() => actions.dialog({
        title: t("Capture volume snapshot", "创建数据卷快照"),
        act: () => actions.mutate(path + "/snapshots", {}, { revision: current.revision }),
      })}>{t("Snapshot", "快照")}</button>
      <button className="quiet-danger" disabled={current.state !== "available"} onClick={() => actions.dialog({
        title: t("Delete volume", "删除数据卷"), destructive: true,
        act: async () => { await actions.mutate(path, {}, { method: "DELETE", revision: current.revision }); select("") },
      })}>{t("Delete", "删除")}</button>
    </>}>
      {snapshots.length === 0 && <EmptyState icon={<HardDrive size={17} />} title={t("No volume snapshots yet", "暂无数据卷快照")}
        description={t("Take a snapshot to preserve the current contents of this volume.", "创建快照，即可保存数据卷的当前内容。")} />}
      <div className="rows">{snapshots.map(snapshot => <div className="row" key={snapshot.snapshot_id}>
        <div><strong>{t(`Snapshot · v${snapshot.source_revision}`, `快照 · v${snapshot.source_revision}`)}</strong></div>
        <span>{size(snapshot.capacity_bytes)}</span>
        <button onClick={() => actions.dialog({
          title: t("Clone volume snapshot", "克隆数据卷快照"), fields: [{ name: "name", label: t("New volume name", "新数据卷名称"), required: true }],
          act: form => actions.mutate("volume-snapshots/" + segment(snapshot.snapshot_id) + "/clones", { name: str(form, "name") }),
        })}>{t("Clone", "克隆")}</button>
        <button className="quiet-danger" onClick={() => actions.dialog({
          title: t("Delete volume snapshot", "删除数据卷快照"), destructive: true,
          act: () => actions.mutate("volume-snapshots/" + segment(snapshot.snapshot_id), {}, { method: "DELETE", revision: current.revision }),
        })}>{t("Delete", "删除")}</button>
      </div>)}</div>
    </Section>}
    {eligible.length > 0 && !demo && <Section title={t("Machine attachments", "机器挂载")} actions={<>
      <select aria-label={t("Machine", "机器")} value={consumer} onChange={event => setConsumer(event.target.value)}>
        <option value="">{t("Select machine", "选择机器")}</option>
        {eligible.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
      </select>
      <button disabled={!current || current.state !== "available" || !actionable || current.runtime_instance_id !== machine?.binding?.runtime_instance_id}
        onClick={() => current && attach(current)}>{running ? t("Hot-attach selected volume", "热挂载所选数据卷") : t("Attach selected volume", "挂载所选数据卷")}</button>
    </>}>
      <Callout error={leases.error} />
      {machine && <State value={machinePowerState(machine)} />}
      {machine && !actionable && <p>{t("Machine must be running or stopped without an active operation to change attachments.", "机器需处于运行中或已停止状态（且无进行中的操作）才可更改挂载。")}</p>}
      {machine && !leases.items && !leases.error && <div className={styles.skeleton} role="status" aria-label={t("Loading volume attachments", "正在加载挂载信息")} />}
      {machine && leases.items?.length === 0 && <EmptyState icon={<HardDrive size={17} />} title={t("No attached volumes", "尚未挂载数据卷")}
        description={running ? t("Select a volume above to live hot-attach it without restarting.", "在上方选择数据卷即可在线热挂载，无需重启。") : t("Select a volume above to attach it to this machine.", "在上方选择数据卷以挂载到此机器。")} />}
      <div className="rows">{leases.items?.map(lease => <div className="row" key={lease.attachment_id}>
        <div><strong>{lease.mount_path ? `${lease.mount_path} (${lease.device_key})` : lease.device_key}</strong><small>{catalog.items?.find(item => item.volume_id === lease.volume_id)?.name ?? t("Volume", "数据卷")}</small></div>
        <span>{lease.mode === "ro" ? t("Read only", "只读") : t("Read and write", "读写")}</span><State value={lease.state} />
        <button className="quiet-danger" disabled={!actionable || !machine} onClick={() => machine && actions.dialog({
          title: running ? t("Live hot-detach volume", "在线热卸载数据卷") : t("Detach volume", "卸载数据卷"),
          description: running ? t("Cleanly unmounts the filesystem inside the guest and removes the block device online. Fails safely if processes are using the mount directory.", "将先在虚拟机内卸载文件系统再在线移除块设备；若目录被占用将安全拒绝。") : undefined,
          destructive: true,
          act: async () => {
            const [volume, target] = await Promise.all([api.getVolume(lease.volume_id), api.getMachine(machine.machine_id)])
            return actions.mutate("volume-attachments/" + segment(lease.attachment_id), {
              expected_volume_revision: volume.revision, expected_generation: target.binding_generation,
            }, { method: "DELETE", revision: target.revision })
          },
        })}>{t("Detach", "卸载")}</button>
      </div>)}</div>
    </Section>}
    {creating && <CreateVolume profiles={runtimeProfiles} demo={demo} actions={actions} close={() => setCreating(false)} />}
  </>
}

function CreateVolume({ profiles, demo, actions, close }: {
  profiles: RuntimeProfile[]; demo: boolean; actions: Actions; close: () => void
}) {
  const [name, setName] = useState(demo ? "my-data" : "")
  const [capacity, setCapacity] = useState(demo ? "10240" : "1024")
  const [worker, setWorker] = useState("")
  const [region, setRegion] = useState("fra")
  const runtime = profiles.find(profile => profile.runtime_instance_id === worker) ?? profiles[0]
  const [busy, setBusy] = useState(false)
  const inFlight = useRef(false)
  const [error, setError] = useState<unknown>()
  const nameValid = name === name.trim() && name.length > 0 && !/[\0\r\n]/.test(name) && new TextEncoder().encode(name).length <= 128
  const bytes = Number(capacity) * capacityMiB
  const valid = nameValid && Number.isSafeInteger(bytes) && bytes > 0 && bytes % 512 === 0 && Boolean(runtime)

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (inFlight.current || !valid || !runtime) return
    inFlight.current = true
    setBusy(true)
    setError(undefined)
    try {
      await actions.mutate("volumes", { name, capacity_bytes: bytes, runtime_instance_id: runtime.runtime_instance_id })
      close()
    } catch (reason) {
      setError(reason)
    } finally {
      inFlight.current = false
      setBusy(false)
    }
  }

  return <Modal open busy={busy} onOpenChange={open => { if (!open) close() }} title={t("New volume", "新建数据卷")} className={styles.smallModal}
    description={t("Create a volume on the Worker that will host its machines.", "在运行机器的工作节点上创建数据卷。")}
    footer={<><Button variant="ghost" onClick={close} disabled={busy}>{t("Cancel", "取消")}</Button>
      <Button variant="primary" type="submit" form="create-volume" disabled={busy || !valid}>{busy ? t("Creating…", "正在创建…") : t("Create", "创建")}</Button></>}>
    <form id="create-volume" className={styles.form} onSubmit={submit}>
      <label>{t("Name", "名称")}<input value={name} placeholder="my-data" aria-invalid={Boolean(name && !nameValid)}
        aria-describedby={name && !nameValid ? "volume-name-error" : undefined} disabled={busy} onChange={event => setName(event.target.value)} /></label>
      {name && !nameValid && <p id="volume-name-error" role="alert">{t("Enter a name up to 128 bytes with no leading or trailing spaces or line breaks.", "名称最多 128 字节，且首尾不能有空格或换行。")}</p>}
      {demo ? <>
        <label>{t("Size", "规格")}<select value={capacity} disabled={busy} onChange={event => setCapacity(event.target.value)}>
          {[10, 20, 50, 100].map(gib => <option key={gib} value={gib * 1024}>{gib} GiB</option>)}
        </select></label>
        <label>{t("Region", "地区")}<select value={region} disabled={busy} onChange={event => setRegion(event.target.value)}>
          <option value="fra">{t("Frankfurt", "法兰克福")}</option><option value="nyc">{t("New York", "纽约")}</option>
        </select></label>
      </> : <>
        <label>{t("Size (MiB)", "容量（MiB）")}<input type="number" min={1} value={capacity} disabled={busy} onChange={event => setCapacity(event.target.value)} /></label>
        <label>{t("Worker", "工作节点")}<select value={runtime?.runtime_instance_id ?? ""} disabled={busy} onChange={event => setWorker(event.target.value)}>
          {profiles.map((profile, index) => <option key={profile.runtime_instance_id} value={profile.runtime_instance_id}>{runtimeOptionLabel(profile, index, profiles)}</option>)}
        </select></label>
      </>}
      <Callout error={error} />
    </form>
  </Modal>
}
