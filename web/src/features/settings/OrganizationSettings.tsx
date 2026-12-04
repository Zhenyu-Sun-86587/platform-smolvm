import { useState } from "react"
import type { FormEvent, ReactNode } from "react"
import { Building2, Plus } from "lucide-react"
import type { Organization, OrganizationRole } from "../../../../sdk/typescript/src/index"
import { api, segment, useCollection } from "../../api"
import { Callout, Section } from "../../common"
import { t } from "../../i18n"
import type { Actions } from "../../main"
import { Button, PageHeader } from "../../ui"
import styles from "./settings.module.css"

type Member = { principal_id: string; username: string; role: OrganizationRole }
type Team = { team_id: string; name: string; role?: "admin" | "member" }
type Invitation = { invitation_id: string; username: string; role: OrganizationRole; accepted_at?: string; revoked_at?: string; token?: string }
type Key = { token_id: string; label: string; revoked_at?: string; scope: { access: string }; token?: string }
type Props = {
  org?: Organization
  tab?: string
  principal?: string
  canWrite: boolean
  platformAdmin: boolean
  revision: number
  actions: Actions
  defaults?: (org: Organization) => ReactNode
  teamSettings?: (org: Organization, team: Team, editable: boolean) => ReactNode
}
const roles = () => <><option value="member">{t("Member", "成员")}</option><option value="admin">{t("Admin", "管理员")}</option></>

export function OrganizationSettings({ org, tab, principal, canWrite, platformAdmin, revision, actions, defaults, teamSettings }: Props) {
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const [result, setResult] = useState("")
  const [teamID, setTeamID] = useState("")
  const [creating, setCreating] = useState(false)
  const path = org ? "organizations/" + segment(org.organization_id) : ""
  const canManage = canWrite && !!org && org.role !== "member"
  const members = useCollection<Member>(path && (tab === "members" || tab === "teams") ? path + "/members" : "", revision)
  const invitations = useCollection<Invitation>(path && canManage && tab === "members" ? path + "/invitations" : "", revision)
  const keys = useCollection<Key>(path && canManage && tab === "keys" ? path + "/keys" : "", revision)
  const teams = useCollection<Team>(path && tab === "teams" ? path + "/teams" : "", revision)
  const team = teams.items?.find(item => item.team_id === teamID)
  const teamPath = team ? path + "/teams/" + segment(team.team_id) : ""
  const teamMembers = useCollection<Member>(teamPath ? teamPath + "/members" : "", revision)
  const canManageTeam = canWrite && Boolean(canManage || team?.role === "admin")
  const nav = [
    ["", t("General", "常规")], ["members", t("Members", "成员")], ["teams", t("Teams", "团队")],
    ["keys", t("Organization keys", "组织 Key")],
    ...(defaults ? [["defaults", t("Defaults", "默认设置")]] : []),
    ...(platformAdmin ? [["platform", t("Platform settings", "平台设置")]] : []),
  ]
  async function run(fn: () => Promise<void>) {
    setBusy(true)
    setError(undefined)
    setResult("")
    try { await fn() } catch (error) { setError(error) } finally { setBusy(false) }
  }
  function submit(fn: (data: FormData) => Promise<void>) {
    return (event: FormEvent<HTMLFormElement>) => {
      event.preventDefault()
      const data = new FormData(event.currentTarget)
      void run(() => fn(data))
    }
  }
  const change = (url: string, body: unknown, method = "POST") => run(async () => {
    await actions.mutate(url, body, { method })
  })

  return <>
    <PageHeader title={t("Organization settings", "组织设置")} icon={<Building2 />}
      actions={canWrite && <Button onClick={() => setCreating(!creating)}><Plus size={14} /> {t("Create organization", "创建组织")}</Button>} />
    <nav className={styles.tabs} aria-label={t("Settings sections", "设置导航")}>
      {nav.map(([id, label]) => <a key={id} href={"#/settings" + (id && "/" + id)} aria-current={(tab ?? "") === id ? "page" : undefined}>{label}</a>)}
    </nav>
    <Callout error={error ?? members.error ?? invitations.error ?? teams.error ?? teamMembers.error ?? keys.error} />
    {result && <section className={styles.previewSection} role="status">
      <textarea readOnly rows={2} value={result} aria-label={t("Invitation link or key", "邀请链接或密钥")} />
      <Button onClick={() => { void navigator.clipboard.writeText(result).catch(setError) }}>{t("Copy", "复制")}</Button>
    </section>}
    {creating && <Section title={t("Create organization", "创建组织")}>
      <form className="fields" onSubmit={submit(async data => {
        const created = await actions.mutate<Organization>("organizations", { name: data.get("name") })
        await api.selectOrganization(created.organization_id)
        location.hash = "#/settings"
        location.reload()
      })}>
        <label>{t("Organization name", "组织名称")} <input name="name" required maxLength={128} /></label>
        <Button type="submit" disabled={busy}>{t("Create", "创建")}</Button>
      </form>
    </Section>}
    {org && !tab && <Section title={t("Identity", "身份")}>
      <dl><dt>{t("Organization ID", "组织 ID")}</dt><dd><code>{org.organization_id}</code></dd></dl>
      <form className="fields" onSubmit={submit(async data => { await actions.mutate(path, { name: data.get("name") }, { method: "PATCH" }) })}>
        <label>{t("Organization name", "组织名称")} <input key={org.name} name="name" defaultValue={org.name} maxLength={128} required readOnly={!canManage} /></label>
        {canManage && <Button type="submit" disabled={busy}>{t("Save", "保存")}</Button>}
      </form>
    </Section>}
    {org && tab === "members" && <>
      <Section title={t("Members", "成员")}>
        {members.items?.map(member => <div className="fields" key={member.principal_id}>
          <strong>{member.username}</strong>
          {canManage && member.principal_id !== principal && member.role !== "owner" &&
            (org.role === "owner" || member.role === "member") ? <>
              {org.role === "owner" && <select aria-label={t("Role", "角色")} value={member.role} disabled={busy}
                onChange={e => { void change(path + "/members/" + segment(member.principal_id), { role: e.target.value }, "PATCH") }}>{roles()}</select>}
              <Button disabled={busy} onClick={() => { void change(path + "/members/" + segment(member.principal_id), {}, "DELETE") }}>{t("Remove", "移除")}</Button>
            </> : <span>{t(member.role)}</span>}
        </div>)}
      </Section>
      {canManage && <Section title={t("Invitations", "邀请")}>
        <form className="fields" onSubmit={submit(async data => {
          const inv = await actions.mutate<Invitation>(path + "/invitations", { username: data.get("username"), role: data.get("role") || "member" })
          if (inv.token) setResult(location.origin + "/#/join-organization?token=" + segment(inv.token))
        })}>
          <label>{t("Username", "用户名")} <input name="username" required maxLength={128} /></label>
          {org.role === "owner" && <label>{t("Role", "角色")} <select name="role">{roles()}</select></label>}
          <Button type="submit" disabled={busy}>{t("Invite", "邀请")}</Button>
        </form>
        {invitations.items?.map(inv => <div className="fields" key={inv.invitation_id}>
          <span>{inv.username}</span> <span>{t(inv.role)}</span>
          {inv.accepted_at ? t("Accepted", "已接受") : inv.revoked_at ? t("Revoked", "已撤回") :
            (org.role === "owner" || inv.role === "member") && <Button disabled={busy}
              onClick={() => { void change(path + "/invitations/" + segment(inv.invitation_id), {}, "DELETE") }}>{t("Revoke", "撤回")}</Button>}
        </div>)}
      </Section>}
    </>}
    {org && tab === "teams" && <>
      <Section title={t("Teams", "团队")}>
        {canManage && <form className="fields" onSubmit={submit(async data => {
          const created = await actions.mutate<Team>(path + "/teams", { name: data.get("name") })
          setTeamID(created.team_id)
        })}>
          <label>{t("Team name", "团队名称")} <input name="name" required maxLength={128} /></label>
          <Button type="submit" disabled={busy}>{t("Create team", "创建团队")}</Button>
        </form>}
        {teams.items?.length === 0 && <p>{t("No teams yet", "暂无团队")}</p>}
        {teams.items?.map(item => <Button key={item.team_id} onClick={() => setTeamID(item.team_id)} aria-pressed={teamID === item.team_id}>{item.name}</Button>)}
      </Section>
      {team && <Section title={team.name}>
        {canManage && <form className="fields" key={team.team_id + team.name} onSubmit={submit(async data => {
          await actions.mutate(teamPath, { name: data.get("name") }, { method: "PATCH" })
        })}>
          <label>{t("Team name", "团队名称")} <input name="name" defaultValue={team.name} required maxLength={128} /></label>
          <Button type="submit" disabled={busy}>{t("Save", "保存")}</Button>
          <Button type="button" disabled={busy} onClick={() => { void change(teamPath, {}, "DELETE") }}>{t("Delete team", "删除团队")}</Button>
        </form>}
        {canManageTeam && <form className="fields" onSubmit={submit(async data => {
          await actions.mutate(teamPath + "/members/" + segment(String(data.get("member"))), { role: data.get("role") }, { method: "PUT" })
        })}>
          <label>{t("Organization member", "组织成员")} <select name="member" required>
            <option value="">{t("Select member", "选择成员")}</option>
            {members.items?.map(member => <option value={member.principal_id} key={member.principal_id}>{member.username}</option>)}
          </select></label>
          <label>{t("Team role", "团队角色")} <select name="role">{roles()}</select></label>
          <Button type="submit" disabled={busy}>{t("Save membership", "保存成员角色")}</Button>
        </form>}
        {teamMembers.items?.map(member => <div className="fields" key={member.principal_id}>
          <span>{member.username}</span> <span>{t(member.role)}</span>
          {canManageTeam && <Button disabled={busy} onClick={() => {
            void change(teamPath + "/members/" + segment(member.principal_id), {}, "DELETE")
          }}>{t("Remove from team", "移出团队")}</Button>}
        </div>)}
        {teamSettings?.(org, team, canManageTeam)}
      </Section>}
    </>}
    {org && tab === "keys" && <Section title={t("Organization keys", "组织 Key")}>
      {canManage ? <>
        <form className="fields" onSubmit={submit(async data => {
          const key = await actions.mutate<Key>(path + "/keys", { label: data.get("label"), access: data.get("access") })
          if (key.token) setResult(key.token)
        })}>
          <label>{t("Label", "名称")} <input name="label" required maxLength={120} /></label>
          <label>{t("Access", "权限")} <select name="access">
            <option value="read">{t("Read", "读取")}</option><option value="manage">{t("Manage", "管理")}</option>
          </select></label>
          <Button type="submit" disabled={busy}>{t("Create key", "创建 Key")}</Button>
        </form>
        {keys.items?.map(key => <div className="fields" key={key.token_id}>
          <span>{key.label}</span> <span>{t(key.scope.access)}</span>
          {key.revoked_at ? t("Revoked", "已撤销") : <Button disabled={busy} onClick={() => {
            void change(path + "/keys/" + segment(key.token_id), {}, "DELETE")
          }}>{t("Revoke", "撤销")}</Button>}
        </div>)}
      </> : <p>{t("Organization owners and admins manage keys.", "组织所有者和管理员可以管理 Key。")}</p>}
    </Section>}
    {org && tab === "defaults" && defaults?.(org)}
  </>
}
