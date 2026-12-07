import { t } from "./i18n"
import { LockKeyhole, Plus } from "lucide-react"
import { useState } from "react"
import type { Machine } from "../../sdk/typescript/src/index"
import { api } from "./api"
import { Callout, Section, State, segment, str, useRemote } from "./common"
import type { Actions } from "./main"
import { Button, EmptyState, PageHeader, Skeleton } from "./ui"

type Scope = "global" | "unattached"
type Kind = "env" | "secret"
type Reference = { kind: Kind; name: string; scope: Scope }
type Entry = Reference & { value?: string; version: number; status: string; domains?: string[]; replace_in?: string[] }
type Catalog = { revision: number; items: Entry[] }
type Config = { env?: Record<string, string>; bindings?: Record<string, Reference> }
type MachineEnvironment = {
  revision: { catalog: number; machine: number }
  configuration: Config
  effective: { variable: string; kind: Kind; name: string; scope: Scope | "machine"; status: string; version?: number; delivery?: "host_bound" }[]
}

type DeliveryResult = { host_bound_delivery?: "applied" | "pending" }
type Trust = {
  status: "not_configured" | "execution_required" | "trust_required" | "installed" | "unavailable"
  reason_code?: string
  machine_revision: number
  execution_epoch?: number
}

const hostBoundParts = ["url", "headers", "body"]
const list = (value: string) => value.split(/[\s,]+/).filter(Boolean)

const scopeOptions = () => [{ value: "global", label: t("Global", "全局") }, { value: "unattached", label: t("Unattached", "未绑定") }]
const scopeLabel = (scope: string) => scope === "global" ? t("Global", "全局") : scope === "unattached" ? t("Unattached", "未绑定") : t("Machine", "机器")
const identity = (entry: Reference) => `${entry.kind}/${entry.scope}/${entry.name}`
const entryPath = (entry: Reference) => "environment/" + identity({ ...entry, name: segment(entry.name) })

export function EnvironmentPage({ actions, revision, machines }: { actions: Actions; revision: number; machines?: Machine[] }) {
  const catalog = useRemote<Catalog>("environment", revision)
  const [machine, setMachine] = useState("")
  const [delivery, setDelivery] = useState<DeliveryResult["host_bound_delivery"]>()
  const edit = (kind: Kind, entry?: Entry) => {
    const current = catalog.data
    if (!current) return
    const secret = kind === "secret"
    actions.dialog({
      title: entry ? (secret ? t(`Rotate ${entry.name}`, `轮换 ${entry.name}`) : t(`Edit ${entry.name}`, `编辑 ${entry.name}`)) : secret ? t("Add secret", "添加密钥") : t("Add variable", "添加变量"),
      submit: entry ? t("Save", "保存") : t("Add", "添加"),
      fields: [
        ...(entry ? [] : [
          { name: "name", label: t("Name", "名称"), required: true },
          { name: "scope", label: t("Scope", "范围"), options: scopeOptions(), value: "global" },
        ]),
        { name: "value", label: t("Value", "值"), type: secret ? "password" : "textarea", value: entry?.value },
        ...(secret ? [
          { name: "domains", label: t("HTTPS destinations", "HTTPS 目标主机"), value: entry?.domains?.join(", "),
            note: t("Separate hostnames with commas. Leave blank for ordinary Guest delivery.", "多个主机名用逗号分隔。留空时，密钥将直接传给客户机。") },
          { name: "parts", label: t("Replace in", "替换位置"), value: entry?.replace_in?.join(", "),
            note: t("Use url, headers, or body. Leave blank to enable all parts for selected destinations.", "可选 url、headers 或 body。留空时，对所选主机启用全部位置。") },
        ] : []),
      ],
      act: async form => {
        const target = entry ?? { kind, name: str(form, "name").trim(), scope: str(form, "scope") as Scope }
        const payload = { value: str(form, "value"), version: entry?.version, ...(entry ? {} : { create_only: true }) }
        const options = { method: "PUT", revision: current.revision }
        if (secret) {
          const domains = list(str(form, "domains"))
          const replaceIn = domains.length ? list(str(form, "parts")) : []
          if (replaceIn.some(part => !hostBoundParts.includes(part))) throw new Error(t("Choose replacement parts from url, headers, and body.", "替换位置可选 url、headers 或 body。"))
          const result = await actions.tracked(intent => api.mutate<DeliveryResult>(entryPath(target),
            { ...payload, domains, replace_in: replaceIn }, { ...options, intent }))
          setDelivery(result.host_bound_delivery)
        } else {
          await actions.mutate(entryPath(target), payload, options)
        }
      },
    })
  }
  const change = (entry: Entry, move: boolean) => {
    const current = catalog.data
    if (!current) return
    const scope = entry.scope === "global" ? "unattached" : "global"
    actions.dialog({
      title: move ? t(`Move ${entry.name} to ${scopeLabel(scope).toLowerCase()}`, `将 ${entry.name} 移至「${scopeLabel(scope)}」`) : t(`Remove ${entry.name}`, `移除 ${entry.name}`),
      description: move ? t("Explicit bindings on current machines follow the entry.", "现有机器上显式设置的绑定会随条目一起移动。") : t("New processes fail to start if their machine explicitly references this entry.", "仍引用此条目的机器将无法启动依赖它的新进程。"),
      submit: move ? t("Move", "移动") : t("Remove", "移除"),
      destructive: !move,
      act: async () => {
        const result = await actions.mutate<DeliveryResult>(entryPath(entry) + (move ? "/move" : ""),
          { version: entry.version, scope: move ? scope : undefined },
          { method: move ? "POST" : "DELETE", revision: current.revision })
        setDelivery(result.host_bound_delivery)
      },
    })
  }
  return <>
    <PageHeader title={t("Environment and secrets", "环境变量与密钥")} icon={<LockKeyhole />}
      actions={<>
        <Button variant="secondary" disabled={!catalog.data} onClick={() => edit("env")}><Plus size={14} /> {t("Add variable", "添加变量")}</Button>
        <Button disabled={!catalog.data} onClick={() => edit("secret")}><Plus size={14} /> {t("Add secret", "添加密钥")}</Button>
      </>} />
    <Callout error={catalog.error} />
    {delivery === "pending" && <p role="status">{t("The catalog change was saved. Worker delivery is pending.", "配置已保存，等待分发到工作节点。")}</p>}
    {catalog.data && <Section title={t(`Catalog · revision ${catalog.data.revision}`, `配置目录 · 版本 ${catalog.data.revision}`)}>
      {!catalog.data.items.length && <EmptyState icon={<LockKeyhole size={17} />}
        title={t("No variables or secrets yet", "暂无变量或密钥")}
        description={t("Add a variable or secret to share it with your machines.", "添加变量或密钥后，即可在机器上使用。")} />}
      <div className="rows">{catalog.data.items.map(entry => <div className="row" key={identity(entry)}>
        <strong>{entry.name}</strong><span>{entry.kind === "secret" ? t("Secret", "密钥") : t("Variable", "变量")} · {scopeLabel(entry.scope)}</span>
        {entry.kind === "env" && <code>{entry.value}</code>}
        {!!entry.domains?.length && <span>{t("Host-bound ·", "限定目标主机 ·")} {entry.domains.join(", ")} · {entry.replace_in?.join(", ")}</span>}
        <span>{t("Version", "版本")} {entry.version}</span>
        <Button variant="secondary" onClick={() => edit(entry.kind, entry)}>{entry.kind === "secret" ? t("Rotate", "轮换") : t("Edit", "编辑")}</Button>
        <Button variant="secondary" onClick={() => change(entry, true)}>{t("Move", "移动")}</Button>
        <Button variant="secondary" onClick={() => change(entry, false)}>{t("Remove", "移除")}</Button>
      </div>)}</div>
    </Section>}
    {!catalog.data && !catalog.error && <Skeleton className="h-24" />}
    <Section title={t("Machine bindings", "机器绑定")}>
      <p>{t("Running processes keep their original environment. New supported processes resolve the current settings.", "运行中的进程保留原有环境变量。支持此功能的新进程将使用最新配置。")}</p>
      <label className="field"><span>{t("Machine", "机器")}</span><select value={machine} onChange={event => setMachine(event.target.value)}>
        <option value="">{t("Select a machine", "选择机器")}</option>
        {machines?.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
      </select></label>
      {machine && <MachineBindings machine={machine} catalog={catalog.data} actions={actions} revision={revision} />}
    </Section>
  </>
}

function MachineBindings({ machine, catalog, actions, revision }: {
  machine: string; catalog?: Catalog; actions: Actions; revision: number
}) {
  const path = `machines/${segment(machine)}/environment`
  const { data, error } = useRemote<MachineEnvironment>(path, revision)
  const [delivery, setDelivery] = useState<DeliveryResult["host_bound_delivery"]>()
  if (!data) return error ? <Callout error={error} /> : <Skeleton className="h-24" />
  const save = async (bindings: Config["bindings"]) => {
    const result = await actions.mutate<DeliveryResult>(path, { env: data.configuration.env, bindings },
      { method: "PUT", revision: data.revision.machine })
    setDelivery(result.host_bound_delivery)
  }
  const bind = () => {
    if (!catalog?.items.length) return
    actions.dialog({
      title: t("Bind environment entry", "绑定环境配置"),
      submit: t("Bind", "绑定"),
      fields: [
        { name: "variable", label: t("Variable name", "变量名"), required: true },
        { name: "reference", label: t("Catalog entry", "目录条目"), options: catalog.items.map(entry => ({
          value: identity(entry), label: `${entry.name} · ${scopeLabel(entry.scope)} · ${entry.kind === "secret" ? t("Secret", "密钥") : t("Variable", "变量")}`,
        })) },
      ],
      act: async form => {
        const selected = catalog.items.find(entry => identity(entry) === str(form, "reference"))
        if (!selected) throw new Error(t("Select a catalog entry.", "请选择目录条目。"))
        const { kind, name, scope } = selected
        await save({ ...data.configuration.bindings, [str(form, "variable").trim()]: { kind, name, scope } })
      },
    })
  }
  const unbind = (variable: string) => actions.dialog({
    title: t(`Unbind ${variable}`, `解除 ${variable} 的绑定`),
    submit: t("Unbind", "解除绑定"),
    act: async () => {
      const bindings = { ...data.configuration.bindings }
      delete bindings[variable]
      await save(bindings)
    },
  })
  return <>
    <p>{t("Machine revision", "机器版本")} {data.revision.machine} {t("· Catalog revision", "· 目录版本")} {data.revision.catalog}</p>
    <Button onClick={bind} disabled={!catalog?.items.length}>{t("Bind entry", "绑定条目")}</Button>
    {delivery === "pending" && <p role="status">{t("The binding change was saved. Worker delivery is pending.", "绑定已保存，等待分发到工作节点。")}</p>}
    <div className="rows">{data.effective.map(entry => <div className="row" key={entry.variable}>
      <strong>{entry.variable}</strong><span>{entry.name} · {scopeLabel(entry.scope)}{entry.delivery === "host_bound" && t(" · Host-bound", " · 限定目标主机")}</span>
      <span>{entry.status === "missing" ? t("Reference missing", "引用的条目不存在") : t(`Version ${entry.version}`, `版本 ${entry.version}`)}</span>
      {data.configuration.bindings?.[entry.variable] && <Button variant="secondary" onClick={() => unbind(entry.variable)}>{t("Unbind", "解除绑定")}</Button>}
    </div>)}</div>
    <MachineTrust path={path + "/host-bound-trust"} actions={actions} revision={revision} />
  </>
}

function MachineTrust({ path, actions, revision }: { path: string; actions: Actions; revision: number }) {
  const { data, error } = useRemote<Trust>(path, revision)
  if (!data) return <Callout error={error} />
  if (data.status === "not_configured") return null
  const epoch = data.execution_epoch
  const install = () => actions.dialog({
    title: t("Install destination-scoped TLS trust", "安装目标主机的 TLS 信任证书"),
    description: t("Install a Worker CA in this Guest's system trust store. Applications with certificate pinning or a private trust store may require ordinary Secret delivery.", "将工作节点的 CA 证书安装到客户机的系统信任库。使用证书固定或独立信任库的应用可能需要直接传入密钥。"),
    submit: t("Install CA", "安装 CA 证书"),
    act: () => actions.mutate(path, { install_ca: true, expected_execution_epoch: epoch },
      { revision: data.machine_revision }),
  })
  return <div className="row">
    <strong>{t("Host-bound TLS trust", "目标主机 TLS 信任")}</strong><State value={data.status} />
    {data.reason_code && <span>{data.reason_code}</span>}
    {data.status === "execution_required" && <span>{t("Start the Guest to install trust for its current execution.", "启动客户机后，即可为本次运行安装信任证书。")}</span>}
    {data.status === "installed" && <span>{t("CA registered for execution", "已注册 CA 证书，运行编号")} {epoch}</span>}
    {data.status === "trust_required" && epoch && <Button variant="secondary" onClick={install}>{t("Install CA", "安装 CA 证书")}</Button>}
  </div>
}
