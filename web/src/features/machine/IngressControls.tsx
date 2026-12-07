import { friendlyText, hasOpaqueID } from "../../display"
import { t } from "../../i18n"
import { useState, type FormEvent } from "react"
import { Globe2 } from "lucide-react"
import { machineIngress, machineIngressPath, type DomainPlan, type MachineIngress, type IngressSettings, type RawProtocol } from "../../../../sdk/typescript/src/machine-ingress"
import { api, Callout, CopyValue, label, State, time } from "../../common"
import { Button } from "../../daytona/button"
import type { Actions } from "../../main"
import { EmptyState } from "../../ui"
import { pageHref } from "../../routes"

type DomainProps = {
  machineID: string; state: MachineIngress; actions: Actions; openDomain: (host: string) => Promise<void>
}

export function IngressControls({ machineID, state, actions, refresh, openDomain }: DomainProps & { refresh: () => void }) {
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const [botEdited, setBotEdited] = useState(false)
  const [botRevision, setBotRevision] = useState(state.settings.revision)
  const [rawPort, setRawPort] = useState("")
  const [rawMode, setRawMode] = useState("tcp")
  const [editingRawPort, setEditingRawPort] = useState<number>()
  if (botRevision !== state.settings.revision) {
    setBotRevision(state.settings.revision)
    setBotEdited(false)
  }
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
      setError(new Error(t("Enter a Guest port between 1 and 65535.", "请输入 1 到 65535 之间的客户机端口。")))
      return
    }
    const body: Partial<Omit<IngressSettings, "revision">> = {
      https_mode: mode, https_port: configured,
      https_protocol: mode === "manual" ? form.get("protocol") as IngressSettings["https_protocol"] : "",
      ssh_enabled: form.get("ssh") === "on",
    }
    if (botEdited && (state.bot_protection_available || form.get("bot") === "off")) {
      body.bot_protection = form.get("bot") as IngressSettings["bot_protection"]
    }
    void change(() => actions.mutate(path + "/settings", body, { method: "PUT", revision: state.settings.revision }))
  }
  const submitRaw = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const port = editingRawPort ?? Number(rawPort)
    const existing = state.raw_ports.find(item => item.guest_port === port)
    void change(async () => {
      await actions.mutate(path + "/raw/" + port, { protocols: rawMode.split(",") as RawProtocol[] },
        { method: "PUT", revision: existing?.revision })
      setEditingRawPort(undefined)
      setRawPort("")
    })
  }
  return <>
    <Callout error={error} />
    <form key={state.settings.revision} className="field-actions" onSubmit={submitSettings}>
      <label className="field">{t("HTTPS mode", "HTTPS 模式")}<select name="mode" defaultValue={state.settings.https_mode}>
        <option value="auto">{t("Auto", "自动")}</option><option value="manual">{t("Manual", "手动")}</option>
      </select></label>
      <label className="field">{t("Guest port", "客户机端口")}<input name="port" type="number" min="1" max="65535" defaultValue={state.settings.https_port || ""} /></label>
      <label className="field">{t("Upstream", "上游服务")}<select name="protocol" defaultValue={state.settings.https_protocol}>
        <option value="">{t("Choose by port", "按端口选择")}</option><option value="http">HTTP</option><option value="https">HTTPS</option>
      </select></label>
      <label className="field">{t("SSH ingress", "SSH 入口")}<select name="ssh" defaultValue={state.settings.ssh_enabled ? "on" : "off"}>
        <option value="on">{t("On", "开启")}</option><option value="off">{t("Off", "关闭")}</option>
      </select></label>
      {(state.bot_protection_available || state.settings.bot_protection !== "off") && <label className="field">{t("Browser check", "浏览器验证")}<select name="bot" defaultValue={state.settings.bot_protection} onChange={() => setBotEdited(true)}>
        <option value="off">{t("Off", "关闭")}</option><option value="sleep_only" disabled={!state.bot_protection_available}>{t("Sleep only", "仅在休眠时")}</option>
        <option value="on" disabled={!state.bot_protection_available}>{t("On", "开启")}</option>
      </select></label>}
      <Button type="submit" size="sm" variant="outline" disabled={busy}>{t("Save settings", "保存设置")}</Button>
    </form>
    <div className="actions">
      <span>{t("Upstream", "上游服务")}{" "}{label(state.default_https.upstream_readiness)}</span>
      {state.default_https.probe?.observed_port && <span>{t("Guest port", "客户机端口")}{" "}{state.default_https.probe.observed_port}</span>}
      {state.default_https.probe?.probe_error && <span>{friendlyText(state.default_https.probe.probe_error)}</span>}
      <Button type="button" size="sm" variant="outline" onClick={refresh}>{t("Refresh ingress status", "刷新入口状态")}</Button>
    </div>
    {(state.raw_available || state.raw_ports.length > 0) && <section aria-label={t("Raw ports", "直通端口")}>
      <h3>{t("Raw ports", "直通端口")}</h3>
      {state.raw_ports.map(item => <div key={item.mapping_id} className="actions">
        {item.public_endpoint && hasOpaqueID(item.public_endpoint)
          ? <details className="disclosure"><summary>{t("Public endpoint", "公共端点")} → :{item.guest_port}</summary><CopyValue value={item.public_endpoint} caption={t("Copy endpoint", "复制端点")} /></details>
          : <code>{item.public_endpoint} → {item.guest_port}</code>}
        {item.protocols.map(protocol => {
          const observed = item.state[protocol]
          return <span key={protocol}>{protocol.toUpperCase()} {label(observed?.listener ?? "unknown")} · {label(observed?.upstream ?? "unobserved")}
            {observed?.last_error && <> · <code>{friendlyText(observed.last_error)}</code></>}</span>
        })}
        <Button type="button" size="sm" variant="outline" disabled={busy || !state.raw_available} onClick={() => {
          setEditingRawPort(item.guest_port)
          setRawPort(String(item.guest_port))
          setRawMode(item.protocols.join(","))
        }}>{t("Edit", "编辑")}</Button>
        <Button type="button" size="sm" variant="outline" disabled={busy}
          onClick={() => void change(() => actions.mutate(path + "/raw/" + item.guest_port, {},
            { method: "DELETE", revision: item.revision }))}>{t("Remove", "移除")}</Button>
      </div>)}
      {state.raw_available ? <form className="field-actions" onSubmit={submitRaw}>
        <label className="field">{t("Guest port", "客户机端口")}<input type="number" min="1" max="65535" required value={rawPort} disabled={editingRawPort !== undefined} onChange={event => setRawPort(event.target.value)} /></label>
        <label className="field">{t("Protocols", "协议")}<select value={rawMode} onChange={event => setRawMode(event.target.value)}>
          <option value="tcp">TCP</option><option value="udp">UDP</option><option value="tcp,udp">{t("TCP and UDP", "TCP 和 UDP")}</option>
        </select></label>
        <Button type="submit" size="sm" variant="outline" disabled={busy}>{editingRawPort !== undefined ? t("Update raw port", "更新直通端口") : t("Publish raw port", "发布直通端口")}</Button>
        {editingRawPort !== undefined && <Button type="button" size="sm" variant="ghost" disabled={busy} onClick={() => { setEditingRawPort(undefined); setRawPort("") }}>{t("Cancel", "取消")}</Button>}
      </form> : null}
    </section>}
    {(state.domains_available || state.domains.length > 0) && <section aria-label={t("Custom HTTPS domains", "自定义 HTTPS 域名")}>
      <div className="actions"><h3>{t("Custom HTTPS domains", "自定义 HTTPS 域名")}</h3><a href={pageHref("domains", machineID)}>{t("View service domains", "查看服务域名")}</a></div>
      <DomainControls machineID={machineID} state={state} actions={actions} openDomain={openDomain} />
    </section>}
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
    {!state.domains.length && <EmptyState icon={<Globe2 size={17} />}
      title={t("No custom domains", "暂无自定义域名")}
      description={state.domains_available
        ? t("Enter a hostname below to connect a domain to this machine.", "输入主机名，即可将域名绑定到这台机器。")
        : t("Custom domain issuing is unavailable on this gateway.", "此网关不支持签发自定义域名证书。")} />}
    <div className="rows">{state.domains.map(item => <div key={item.domain_id} className="row">
      <code>{item.host}</code><State value={item.state} />
      {item.error_stage && <span>{label(item.error_stage)}</span>}
      {item.reason && <code>{friendlyText(item.reason)}</code>}
      {item.renewal_status && <span>{t("Renewal", "续期状态")}{" "}{label(item.renewal_status)}</span>}
      {item.checked_at && <span>{t("Checked", "检查时间")}{" "}<time dateTime={item.checked_at}>{time(item.checked_at)}</time></span>}
      {item.expires_at && <span>{t("Expires", "到期时间")}{" "}<time dateTime={item.expires_at}>{time(item.expires_at)}</time></span>}
      {item.dns_records.length > 0 && <details className="disclosure"><summary>{t("DNS records", "DNS 记录")}</summary>
        <ul>{item.dns_records.map(record => <li key={record.name}><code>{hasOpaqueID(record.name) ? <CopyValue value={record.name} caption={t("Copy DNS name", "复制记录名称")} /> : record.name} {record.type} {hasOpaqueID(record.value) ? <CopyValue value={record.value} caption={t("Copy DNS value", "复制记录值")} /> : record.value}</code></li>)}</ul>
      </details>}
      {item.state === "active" && <Button type="button" size="sm" variant="outline" disabled={busy}
        onClick={() => void change(() => openDomain(item.host))}>{t("Open preview ↗", "打开预览 ↗")}</Button>}
      <Button type="button" size="sm" variant="outline" disabled={busy} onClick={() => actions.dialog({
        title: t("Unbind domain", "解绑域名"), description: item.host, submit: t("Unbind", "解绑"), destructive: true,
        act: () => actions.mutate(path + encodeURIComponent(item.host), {}, { method: "DELETE", revision: item.revision }),
      })}>{t("Unbind", "解绑")}</Button>
    </div>)}</div>
    {state.domains_available ? <form className="field-actions" onSubmit={submitPlan}>
      <label className="field">{t("Hostname", "主机名")}<input name="hostname" placeholder="app.example.com" required disabled={busy} onChange={() => setPlan(undefined)} /></label>
      <Button type="submit" size="sm" variant="outline" disabled={busy}>{t("Plan DNS", "生成 DNS 配置")}</Button>
    </form> : state.domains.length > 0 && <p className="subtle">{t("Custom domain issuing is unavailable on this gateway.", "此网关不支持签发自定义域名证书。")}</p>}
    {plan && <div>
      <p>{t("Certificate issuer ·", "证书签发方 ·")}{" "}{plan.issuance === "acme" ? "ACME" : t("Local CA", "本地 CA")}</p>
      <ul>{plan.dns_records.map(record => <li key={record.name}><code>{hasOpaqueID(record.name) ? <CopyValue value={record.name} caption={t("Copy DNS name", "复制记录名称")} /> : record.name} {record.type} {hasOpaqueID(record.value) ? <CopyValue value={record.value} caption={t("Copy DNS value", "复制记录值")} /> : record.value}</code></li>)}</ul>
      <Button type="button" size="sm" variant="outline" disabled={busy} onClick={() => void change(async () => {
        await actions.mutate(path + encodeURIComponent(plan.host), { confirm: true }, { method: "PUT" })
        setPlan(undefined)
      })}>{t("Confirm", "确认")}{" "}{plan.host}</Button>
    </div>}
  </>
}
