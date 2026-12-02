import { t } from "../../i18n"
import { useState } from "react"
import { ChevronLeft, ChevronRight, X } from "lucide-react"
import { Button, Modal } from "../../ui"
import { PreviewBrandLogo } from "../catalog/PreviewBrandLogo"
import styles from "./dashboard.module.css"

const agents = [
  { name: "Claude Code", logo: "claude" },
  { name: "Codex", logo: "codex" },
  { name: "Antigravity", logo: "antigravity" },
] as const
const workspaceTips = () => [
  { category: t("Coding agents", "编程智能体"), title: t("Connect your coding agent", "连接编程智能体"),
    description: t("Sign in once and Claude Code, Codex or Antigravity is signed in on all your private machines.", "登录一次，即可在你的所有私有机器上使用 Claude Code、Codex 或 Antigravity。") },
  { category: t("Integrations", "集成"), title: t("Connect your accounts", "连接账户"),
    description: t("Browse connections that make your tools available to machines and agents.", "连接常用工具，让机器和智能体可直接使用。"), href: "#/integrations" },
  { category: t("Command line", "命令行"), title: t("Manage machines from the CLI", "通过命令行管理机器"),
    description: t("Use the CLI to create machines, list running guests, and inspect operations.", "在命令行创建机器、查看运行中的虚拟机和操作记录。"), command: "sandboxctl machines list" },
  { category: t("Connect", "连接"), title: t("SSH into a machine", "通过 SSH 连接机器"),
    description: t("If you have manage access, you can use this command on machines that support managed SSH. Open the machine’s connection options to check.", "拥有管理权限后，即可使用此命令连接支持托管 SSH 的机器。可在机器连接选项中查看支持情况。"), command: "sandboxctl ssh MACHINE" },
  { category: t("Reusable images", "可复用镜像"), title: t("Create a reusable snapshot", "创建可复用快照"),
    description: t("Capture a machine as a snapshot to preserve a restore point.", "为机器创建快照，保留可恢复的状态。"), href: "#/snapshots" },
]

export function DashboardIntro() {
  const [visible, setVisible] = useState(true)
  const [position, setPosition] = useState(0)
  const [agent, setAgent] = useState("")
  if (!visible) return null
  const tips = workspaceTips()
  const tip = tips[position]
  function step(offset: number) {
    setPosition(value => (value + tips.length + offset) % tips.length)
  }
  return <section className={styles.intro} aria-label={t("Workspace tips", "工作区使用指南")}>
    <button type="button" className={styles.dismiss} aria-label={t("Dismiss", "关闭")} onClick={() => setVisible(false)}><X size={14} /></button>
    <div>
      <span className={styles.tipCategory}>{tip.category}</span>
      <h2>{tip.title}</h2>
      <p>{tip.description}</p>
      {position === 0 && <div className={styles.agentCards}>{agents.map(({ name, logo }) =>
        <div className={styles.example} key={name}>
          <PreviewBrandLogo logo={logo} size={18} /><strong>{name}</strong>
          <Button size="sm" onClick={() => setAgent(name)} aria-label={t(`Connect ${name}`, `连接 ${name}`)}>{t("Connect", "连接")}</Button>
        </div>)}</div>}
      {tip.href && <a href={tip.href}>{t("View", "查看")} {tip.category.toLowerCase()} <span aria-hidden="true">→</span></a>}
      {tip.command && <pre>{tip.command}</pre>}
    </div>
    <div className={styles.tipNavigation}>
      <button type="button" aria-label={t("Previous tip", "上一条提示")} onClick={() => step(-1)}><ChevronLeft size={14} /></button>
      <div>{tips.map(({ title }, index) => <button type="button" key={title} aria-label={title}
        aria-current={position === index ? "true" : undefined} onClick={() => setPosition(index)} />)}</div>
      <button type="button" aria-label={t("Next tip", "下一条提示")} onClick={() => step(1)}><ChevronRight size={14} /></button>
    </div>
    {agent && <Modal open onOpenChange={open => { if (!open) setAgent("") }} title={t(`Connect ${agent}`, `连接 ${agent}`)}
      description={t("Agent connections are shown in the reference preview.", "此预览展示智能体连接方式。")}
      footer={<Button onClick={() => setAgent("")}>{t("Close", "关闭")}</Button>}><p>{t("Sign-in is unavailable in this deployment.", "当前部署暂不支持登录。")}</p></Modal>}
  </section>
}
