import type { Operation } from "../../../../sdk/typescript/src/index"
import { api } from "../../api"
import { machinePowerState } from "../../common"
import { t } from "../../i18n"
import type { Actions } from "../../main"

export type DiskSetup = {
  step: "machine" | "volume" | "attach" | "start" | "done"
  machineID?: string
  operationID?: string
  volumeID?: string
}

function dataVolumeName(name: string) {
  const stem = name.replace(/[\p{Cc}\p{White_Space}]+/gu, " ").trim() || "machine"
  // The volume API allows 128 UTF-8 bytes, including the "-data" suffix.
  const { read } = new TextEncoder().encodeInto(stem, new Uint8Array(123))
  return stem.slice(0, read).trimEnd() + "-data"
}

export async function provisionDataDisk(created: Operation, sizeGiB: number, mountPath: string, start: boolean, actions: Actions,
  report: (progress: DiskSetup) => void, signal: AbortSignal) {
  let machineID = created.machine_id
  let volumeID: string | undefined
  const show = (step: DiskSetup["step"], operationID?: string) => report({ step, operationID, machineID, volumeID })
  const wait = (step: DiskSetup["step"], op: Operation) => {
    show(step, op.operation_id)
    return api.waitOperationSuccess(op.operation_id, { signal })
  }

  const finished = await wait("machine", created)
  machineID = finished.machine_id ?? machineID
  if (!machineID) throw new Error(t("The create operation returned no machine ID.", "创建操作未返回机器 ID。"))
  show("volume")
  const machine = await api.getMachine(machineID, signal)
  const runtime = machine.binding?.runtime_instance_id
  if (!runtime || !machine.binding_generation || machine.operation_id || machinePowerState(machine) !== "stopped") {
    throw new Error(t("A stopped machine with an assigned runtime is required to add a data disk.", "添加数据盘需要机器已停止并已分配运行时。"))
  }
  const capacity = sizeGiB * 1024 ** 3
  const disk = await wait("volume", await actions.tracked(intent => api.createVolume({
    name: dataVolumeName(machine.name), capacity_bytes: capacity, lifecycle: "machine", runtime_instance_id: runtime,
  }, { intent, signal })))
  const result = disk.result?.volume
  if (!result || typeof result !== "object" || !("volume_id" in result) || typeof result.volume_id !== "string" || !result.volume_id) {
    throw new Error(t("The volume operation returned no volume ID.", "数据卷操作未返回数据卷 ID。"))
  }
  volumeID = result.volume_id
  show("attach")
  const volume = await api.getVolume(volumeID, signal)
  if (volume.volume_id !== volumeID || volume.runtime_instance_id !== runtime || volume.capacity_bytes !== capacity ||
      volume.lifecycle !== "machine" || volume.state !== "available" || !volume.revision) {
    throw new Error(t("The created data disk no longer matches the request.", "已创建的数据盘与请求不符。"))
  }
  const generation = machine.binding_generation
  await wait("attach", await actions.tracked(intent => api.attachVolume(machine.machine_id, {
    volume_id: volume.volume_id, device_key: "auto", mount_path: mountPath || "~/data", mode: "rw", expected_volume_revision: volume.revision,
  }, { generation, revision: machine.revision, intent, signal })))
  if (start) {
    show("start")
    // Read the machine revision first. A concurrent detach must either be visible
    // in the volume read below or invalidate this revision before start.
    const latest = await api.getMachine(machine.machine_id, signal)
    if (latest.binding_generation !== generation || latest.binding?.runtime_instance_id !== runtime ||
        latest.operation_id || machinePowerState(latest) !== "stopped") {
      throw new Error(t("The machine binding or power state changed before startup.", "启动前机器绑定或电源状态已变更。"))
    }
    const attached = await api.getVolume(volumeID, signal)
    if (!attached.attachments?.some(lease => lease.mode === "rw" && lease.state === "reserved")) {
      throw new Error(t("The data disk is no longer reserved for startup.", "启动前无法确认数据盘的连接状态。"))
    }
    await wait("start", await actions.tracked(intent => api.changePower(machine.machine_id, "start",
      { generation, revision: latest.revision, intent, signal })))
  }
  show("done")
}
