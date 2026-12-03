import type { Capability } from "../../../../sdk/typescript/src/index"
import { label, Section } from "../../common"
import { friendlyText } from "../../display"
import { t } from "../../i18n"
import styles from "./settings.module.css"

const capabilityNames: Record<string, [string, string]> = {
  "boot.system": ["System boot", "虚拟机启动"],
  "boot.system_state_restore": ["Boot from checkpoint", "从检查点启动"],
  "boot.live_compute_growth": ["Live CPU and RAM growth", "在线 CPU 和内存扩容"],
  "boot.kernel_cow_ram": ["Kernel copy-on-write", "内核写时复制"],
  "lifecycle.standby": ["Standby", "待机"], "lifecycle.standby_wake": ["Wake from standby", "待机唤醒"],
  "lifecycle.stop": ["Cold stop", "冷停止"], "state.hibernate": ["Hibernation", "休眠"],
  "state.live_fork": ["Live fork", "在线派生"], "state.clone_ready": ["Clone preparation", "克隆准备"],
  "state.independent_fork": ["Independent fork", "独立派生"], "state.fork_batch": ["Batch fork", "批量派生"],
  "state.checkpoint": ["Checkpoint", "检查点"], "state.restore": ["Restore", "恢复"],
  "state.rollback": ["Rollback", "回滚"], "storage.multidisk_capture": ["Multi-disk capture", "多盘快照"],
  "storage.block_attach": ["Block volume attach", "块存储挂载"],
  "network.native_reidentity": ["Network identity renewal", "网络标识更新"],
  "network.fixed_internal": ["Fixed internal IP", "固定内网地址"],
  "network.native": ["Native networking", "原生网络"],
  "network.tap": ["TAP networking", "TAP 网卡"],
  "network.tap_restore": ["TAP state restore", "TAP 网卡恢复"],
}

function CapabilityList({ entries }: { entries: [string, Capability][] }) {
  return <ul className={styles.capabilities}>{entries.map(([name, cap]) =>
    <li key={name} data-supported={cap.supported} title={friendlyText(cap.message)}><i aria-hidden="true" />
      {capabilityNames[name] ? t(...capabilityNames[name]) : label(name.replaceAll(".", " · "))}
    </li>)}</ul>
}

export function Capabilities({ values }: { values?: Record<string, Capability> }) {
  const entries = Object.entries(values ?? {}).sort(([a], [b]) => a.localeCompare(b))
  if (!entries.length) return null
  const supported = entries.filter(([, cap]) => cap.supported)
  const unavailable = entries.filter(([, cap]) => !cap.supported && cap.status === "unsupported")
  const unknown = entries.filter(([, cap]) => !cap.supported && cap.status !== "unsupported")
  return <Section title={t("Capabilities", "可用能力")}>
    {supported.length > 0 && <div className={styles.capabilityGroup}><h3>{t("Ready capabilities")}</h3><CapabilityList entries={supported} /></div>}
    {unavailable.length > 0 && <div className={styles.capabilityGroup}><h3>{t("Unavailable in this environment")}</h3><CapabilityList entries={unavailable} /></div>}
    {unknown.length > 0 && <details className="disclosure"><summary>{t("Runtime has not reported support")} · {unknown.length}</summary>
      <CapabilityList entries={unknown} /></details>}
  </Section>
}
