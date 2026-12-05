import { t } from "../../i18n"
import { useRef, useState } from "react"
import type { FormEvent } from "react"
import { Copy, KeyRound, Plus } from "lucide-react"
import type { Machine, MachineTokenAction, Token, TokenSpec } from "../../../../sdk/typescript/src/index"
import { useCollection } from "../../api"
import { Callout, label, segment, time } from "../../common"
import type { Actions } from "../../main"
import { Button, Modal, PageHeader } from "../../ui"
import { CommandPreview } from "../catalog/CommandPreview"
import { operationTarget } from "../operations/OperationResults"
import { DocumentationLink } from "../catalog/DocumentationLink"
import catalog from "../catalog/catalog.module.css"
import styles from "./settings.module.css"

export function ApiKeys({ actions, revision, create, machines }: { actions: Actions; revision: number; create?: boolean; machines?: Machine[] }) {
  const keys = useCollection<Token>("tokens", revision)
  const [newKey, setNewKey] = useState(false)
  function close() {
    setNewKey(false)
    if (new URLSearchParams(location.hash.split("?")[1]).get("action") === "new") location.hash = "/api-keys"
  }
  function revoke(token: Token) {
    actions.dialog({
      title: t("Revoke API key"),
      description: t(`Requests authenticated with ${token.label || t("API key", "API 密钥")} will be rejected after revocation.`, `撤销后，使用 ${token.label || t("API key", "API 密钥")} 验证的请求将被拒绝。`),
      submit: t("Revoke"),
      destructive: true,
      act: () => actions.mutate("tokens/" + segment(token.token_id), {}, { method: "DELETE", revision: token.revision }),
    })
  }
  return <>
    <PageHeader title={t("API keys")} icon={<KeyRound />} description={t("Programmatic credentials for the platform API and CLI.")}
      actions={<><DocumentationLink /><Button variant="primary" onClick={() => setNewKey(true)}><Plus size={15} /> {t("Create key")}</Button></>} />
    <Callout error={keys.error} />
    {!keys.items && !keys.error && <div className={catalog.skeleton} role="status" aria-label={t("Loading API keys")} />}
    {keys.items?.length === 0 && <section className={catalog.featurePanel} data-split="true">
      <div><span className={catalog.panelKicker}>{t("No API keys")}</span>
        <h2>{t("Create an API key")}</h2><p>{t("Use a key in CI or scripts that call the platform API.")}</p>
        <Button className={catalog.neutralPrimary} variant="primary" onClick={() => setNewKey(true)}>{t("Create key")}</Button></div>
      <div><CommandPreview command="pock credentials tokens create --help" /></div>
    </section>}
    {!!keys.items?.length && <div className={catalog.tableFrame}><table className={catalog.table}>
      <thead><tr>{[t("Key"), t("Access", "权限"), t("Created"), t("Expires"), t("Actions")].map(column => <th key={column} scope="col">{column}</th>)}</tr></thead>
      <tbody>{keys.items.map(token => <tr key={token.token_id}>
        <td><strong>{token.label || t("API key", "API 密钥")}</strong></td>
        <td>{token.scope.access === "machine" ? <>
          {t("Machine token", "机器令牌")} <small>{token.scope.actions.map(label).join(", ")}</small>
          <small>{token.scope.machine_ids.map(id => operationTarget(machines, id)).join(", ")}</small>
        </> : <>{label(token.scope.access)}{token.scope.machine_id && <small>{operationTarget(machines, token.scope.machine_id)}</small>}</>}</td>
        <td>{time(token.created_at)}</td><td>{token.expires_at ? time(token.expires_at) : t("No expiry")}</td>
        <td>{token.revoked_at ? t(`Revoked ${time(token.revoked_at)}`, `撤销于 ${time(token.revoked_at)}`) : <Button size="sm" variant="ghost"
          onClick={() => revoke(token)}>{t("Revoke")}</Button>}</td>
      </tr>)}</tbody>
    </table></div>}
    {(newKey || create) && <NewKey actions={actions} machines={machines} close={close} />}
  </>
}

function NewKey({ actions, close, machines }: { actions: Actions; close: () => void; machines?: Machine[] }) {
  const [name, setName] = useState("")
  const [access, setAccess] = useState<TokenSpec["scope"]["access"]>("read")
  const [machine, setMachine] = useState("")
  const [selectedMachines, setSelectedMachines] = useState<string[]>([])
  const [allowExec, setAllowExec] = useState(true)
  const [allowFiles, setAllowFiles] = useState(true)
  const [expiry, setExpiry] = useState("")
  const [lifetime, setLifetime] = useState("60")
  const [machineExpiry, setMachineExpiry] = useState("")
  const [issued, setIssued] = useState<Token>()
  const [busy, setBusy] = useState(false)
  const [copied, setCopied] = useState(false)
  const [error, setError] = useState<unknown>()
  const inFlight = useRef(false)
  const validMachine = machines?.some(item => item.machine_id === machine)
  const machineScope = access === "machine"
  const customLifetime = machineScope && lifetime === "custom"
  const expiryDate = Date.parse(machineScope ? machineExpiry : expiry)
  const validScope = machineScope
    ? selectedMachines.length > 0 && selectedMachines.every(id => machines?.some(item => item.machine_id === id)) && (allowExec || allowFiles)
    : machine ? validMachine : access !== "tunnel"
  const validExpiry = machineScope ? !customLifetime || (expiryDate > Date.now() && expiryDate <= Date.now() + 86_400_000)
    : !expiry || expiryDate > Date.now()
  const valid = Boolean(name.trim()) && new TextEncoder().encode(name).length <= 120 && validScope && validExpiry
  const title = issued ? t("API key created") : t("Create API key")

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (inFlight.current || !valid) return
    inFlight.current = true
    setBusy(true)
    setError(undefined)
    const permitted: MachineTokenAction[] = []
    if (allowExec) permitted.push("exec")
    if (allowFiles) permitted.push("files")
    const expiresAt = customLifetime || (!machineScope && expiry) ? new Date(expiryDate).toISOString()
      : machineScope && lifetime !== "60" ? new Date(Date.now() + Number(lifetime) * 60_000).toISOString() : undefined
    const request: TokenSpec = {
      label: name,
      scope: access === "machine" ? { access, machine_ids: selectedMachines, actions: permitted }
        : { access, ...(machine ? { machine_id: machine } : {}) },
      ...(expiresAt ? { expires_at: expiresAt } : {}),
    }
    try {
      setIssued(await actions.mutate<Token>("tokens", request))
    } catch (reason) {
      setError(reason)
    } finally {
      inFlight.current = false
      setBusy(false)
    }
  }

  async function copy() {
    if (!issued?.token) return
    try {
      await navigator.clipboard.writeText(issued.token)
      setCopied(true)
    } catch (reason) {
      setError(reason)
    }
  }

  return <Modal open busy={busy} onOpenChange={open => { if (!open) close() }} title={title} className={styles.keyModal}
    description={issued ? undefined : t("Choose what this key can access and how long it is valid.", "设置密钥的访问范围和有效期。")}
    footer={issued ? <Button variant="primary" onClick={close}>{t("Done")}</Button> : <>
      <Button variant="ghost" onClick={close} disabled={busy}>{t("Cancel")}</Button>
      <Button variant="primary" type="submit" form="api-key-form" disabled={!valid || busy}>{busy ? t("Creating…") : t("Create key")}</Button>
    </>}>
    {issued ? <div className={catalog.form}>
      <p>{issued.token ? t("Copy this key now. Its secret is shown once.") :
        t("The server returned an existing key without its secret. Revoke that key to replace it.")}</p>
      {issued.token && <label>{t("API key")}<input readOnly autoComplete="off" spellCheck={false} value={issued.token}
        onFocus={event => event.currentTarget.select()} /></label>}
      {issued.token && <Button onClick={copy}><Copy size={14} /> {copied ? t("Copied") : t("Copy key")}</Button>}
      <span role="status" className="sr-only">{copied ? t("API key copied") : ""}</span>
      <Callout error={error} />
    </div> : <form id="api-key-form" className={`${catalog.form} ${styles.keyForm}`} onSubmit={submit}>
      <label>{t("Label")}<input value={name} placeholder={t("e.g. CI deployment", "例如：CI 部署")} disabled={busy} required onChange={event => setName(event.target.value)} /></label>
      <label>{t("Access")}<select value={access} disabled={busy} onChange={event => {
        const value = event.target.value
        if (value === "read" || value === "manage" || value === "tunnel" || value === "machine") setAccess(value)
      }}><option value="read">{t("Read")}</option><option value="manage">{t("Manage")}</option>
        <option value="tunnel">{t("Tunnel")}</option><option value="machine">{t("Machine token", "机器令牌")}</option></select></label>
      {machineScope ? <div className={styles.keyScope}>
        <fieldset disabled={busy}>
          <legend>{t("Machines", "机器")}</legend>
          {machines?.length ? <div className={styles.keyMachineList}>{machines.map(item => <label key={item.machine_id}>
            <input type="checkbox" checked={selectedMachines.includes(item.machine_id)} onChange={event => {
              setSelectedMachines(event.target.checked ? [...selectedMachines, item.machine_id] : selectedMachines.filter(id => id !== item.machine_id))
            }} /> <span>{item.name}</span>
          </label>)}</div> : <p>{machines ? t("No machines available. Create a machine before issuing a machine token.", "目前没有可选机器。请先创建机器，再签发机器令牌。")
            : t("Loading machines…", "正在加载机器…")}</p>}
        </fieldset>
        <fieldset disabled={busy}>
          <legend>{t("Allowed actions", "允许的操作")}</legend>
          <div className={styles.keyActions}>
            <label><input type="checkbox" checked={allowExec} onChange={event => setAllowExec(event.target.checked)} />{t("Run commands", "执行命令")}</label>
            <label><input type="checkbox" checked={allowFiles} onChange={event => setAllowFiles(event.target.checked)} />{t("Read and write files", "读写文件")}</label>
          </div>
        </fieldset>
      </div> : <label>{t("Machine")}{access !== "tunnel" && t(" (optional)")}
        <select value={machine} disabled={busy} required={access === "tunnel"} onChange={event => setMachine(event.target.value)}>
          <option value="">{access === "tunnel" ? t("Select a machine…", "选择机器…") : t("All machines", "全部机器")}</option>
          {machines?.map(item => <option key={item.machine_id} value={item.machine_id}>{item.name}</option>)}
        </select></label>}
      {machineScope ? <label>{t("Valid for", "有效期")}<select value={lifetime} disabled={busy} onChange={event => setLifetime(event.target.value)}>
        <option value="15">{t("15 minutes", "15 分钟")}</option><option value="60">{t("1 hour", "1 小时")}</option>
        <option value="240">{t("4 hours", "4 小时")}</option><option value="1440">{t("24 hours", "24 小时")}</option>
        <option value="custom">{t("Custom time", "自定义时间")}</option>
      </select></label> : <label>{t("Expiry (optional)", "到期时间（可选）")}<input type="datetime-local" value={expiry} disabled={busy}
        onChange={event => setExpiry(event.target.value)} /><small>{expiry && !validExpiry ? t("Choose a future time.", "请选择将来的时间。")
          : t("Your local time. Leave empty for no expiry.", "使用本地时间，留空则不过期。")}</small></label>}
      {customLifetime && <label>{t("Expiry", "到期时间")}<input type="datetime-local" value={machineExpiry} disabled={busy} required
        onChange={event => setMachineExpiry(event.target.value)} />
        <small>{t("Choose a local time within the next 24 hours.", "请选择未来 24 小时内的本地时间。")}</small></label>}
      <Callout error={error} />
    </form>}
  </Modal>
}
