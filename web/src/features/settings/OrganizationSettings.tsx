import { useState } from "react"
import type { FormEvent, ReactNode } from "react"
import { Building2, KeyRound, MailPlus, Plus, Users } from "lucide-react"
import type { Organization, OrganizationRole } from "../../../../sdk/typescript/src/index"
import { api, segment, useCollection } from "../../api"
import { Callout, CopyValue, Section, State } from "../../common"
import { t } from "../../i18n"
import type { Actions } from "../../main"
import { Button, EmptyState, Modal, PageHeader, Skeleton } from "../../ui"
import catalog from "../catalog/catalog.module.css"
import styles from "./settings.module.css"

type Member = { principal_id: string; username: string; role: OrganizationRole }
type Team = { team_id: string; name: string; role?: "admin" | "member" }
type Invitation = { invitation_id: string; username: string; role: OrganizationRole; expires_at?: string; accepted_at?: string; revoked_at?: string; token?: string }
type Key = { token_id: string; label: string; revoked_at?: string; scope: { access: string }; token?: string }
type Editor = "organization" | "invitation" | "team" | "membership" | "key"
type Receipt = { title: string; label: string; value: string }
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

function roleName(role: OrganizationRole) {
  if (role === "owner") return t("Owner", "所有者")
  return role === "admin" ? t("Admin", "管理员") : t("Member", "成员")
}

function SettingsTable({ label, columns, children }: { label: string; columns: string[]; children: ReactNode }) {
  return <div className={catalog.tableFrame}><table className={catalog.table} aria-label={label}>
    <thead><tr>{columns.map(column => <th key={column} scope="col">{column}</th>)}</tr></thead>
    <tbody>{children}</tbody>
  </table></div>
}

export function OrganizationSettings({ org, tab, principal, canWrite, platformAdmin, revision, actions, defaults, teamSettings }: Props) {
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const [editor, setEditor] = useState<Editor>()
  const [receipt, setReceipt] = useState<Receipt>()
  const [teamID, setTeamID] = useState("")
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
  const names = {
    organization: t("Create organization", "创建组织"),
    invitation: t("Invite member", "邀请成员"),
    team: t("Create team", "创建团队"),
    membership: t("Add or edit a member", "添加成员或修改角色"),
    key: t("Create key", "创建密钥"),
  }
  const nav = [
    ["", t("General", "常规")], ["members", t("Members", "成员")], ["teams", t("Teams", "团队")],
    ["keys", t("Organization keys", "组织密钥")],
    ...(defaults ? [["defaults", t("Defaults", "默认设置")]] : []),
    ...(platformAdmin ? [["platform", t("Platform settings", "平台设置")]] : []),
  ]
  const roleLabel = t("Role", "角色")
  const accessLabel = t("Access", "权限")
  const nameLabel = t("Name", "名称")
  const actionsLabel = t("Actions", "操作")
  const teamName = t("Team name", "团队名称")
  const orgName = t("Organization name", "组织名称")
  const empty = (title: string, description?: string) => <EmptyState title={title} description={description} />

  async function run(fn: () => Promise<void>) {
    setBusy(true)
    setError(undefined)
    try { await fn() } catch (reason) { setError(reason) } finally { setBusy(false) }
  }

  function submit(fn: (data: FormData) => Promise<void>) {
    return (event: FormEvent<HTMLFormElement>) => {
      event.preventDefault()
      const data = new FormData(event.currentTarget)
      void run(() => fn(data))
    }
  }

  function openEditor(mode: Editor) {
    setError(undefined)
    setReceipt(undefined)
    setEditor(mode)
  }

  function closeEditor() {
    setEditor(undefined)
    setReceipt(undefined)
    setError(undefined)
  }

  async function saveEditor(data: FormData) {
    switch (editor) {
      case "organization": {
        const created = await actions.mutate<Organization>("organizations", { name: data.get("name") })
        await api.selectOrganization(created.organization_id)
        location.hash = "#/settings"
        location.reload()
        return
      }
      case "invitation": {
        const inv = await actions.mutate<Invitation>(path + "/invitations", { username: data.get("username"), role: data.get("role") || "member" })
        if (inv.token) setReceipt({
          title: t("Invitation created", "已创建邀请"),
          label: t("Invitation link", "邀请链接"),
          value: location.origin + "/#/join-organization?token=" + segment(inv.token),
        })
        break
      }
      case "team": {
        const created = await actions.mutate<Team>(path + "/teams", { name: data.get("name") })
        setTeamID(created.team_id)
        break
      }
      case "membership":
        await actions.mutate(teamPath + "/members/" + segment(String(data.get("member"))), { role: data.get("role") }, { method: "PUT" })
        break
      case "key": {
        const key = await actions.mutate<Key>(path + "/keys", { label: data.get("label"), access: data.get("access") })
        setReceipt({
          title: t("Organization key created", "已创建组织密钥"),
          label: t("Organization key", "组织密钥"),
          value: key.token ?? "",
        })
        break
      }
    }
    setEditor(undefined)
  }

  const actionButton = (mode: Editor) => <Button variant={mode === "organization" ? "secondary" : "primary"} onClick={() => openEditor(mode)}>
    {mode === "invitation" ? <MailPlus size={15} /> : <Plus size={15} />} {names[mode]}
  </Button>
  const change = (url: string, body: unknown, method: string) => run(async () => {
    await actions.mutate(url, body, { method })
  })

  function remove(url: string, title: string, description: string, label: string) {
    actions.dialog({ title, description, submit: label, destructive: true,
      act: () => actions.mutate(url, {}, { method: "DELETE" }) })
  }

  const opening = members.error ?? invitations.error ?? teams.error ?? teamMembers.error ?? keys.error
  return <>
    <PageHeader title={t("Organization settings", "组织设置")} icon={<Building2 />} description={org?.name}
      actions={canWrite && actionButton("organization")} />
    <nav className={styles.tabs} aria-label={t("Settings sections", "设置导航")}>
      {nav.map(([id, label]) => <a key={id} href={"#/settings" + (id && "/" + id)} aria-current={(tab ?? "") === id ? "page" : undefined}>{label}</a>)}
    </nav>
    <div className={styles.organizationPanels}>
      <Callout error={opening ?? (!editor && !receipt ? error : undefined)} />
      {org && !tab && <Section title={t("Organization profile", "组织资料")}>
        <form className={catalog.form + " " + styles.organizationForm} onSubmit={submit(async data => {
          await actions.mutate(path, { name: data.get("name") }, { method: "PATCH" })
        })}>
          <label>{orgName}<input key={org.name} name="name" defaultValue={org.name} maxLength={128} required readOnly={!canManage} /></label>
          <div className={styles.organizationIdentity}>
            <span>{t("Organization ID", "组织 ID")}</span>
            <code>{org.organization_id}</code>
            <CopyValue value={org.organization_id} caption={t("Copy ID", "复制 ID")} />
          </div>
          {canManage && <div className={styles.organizationActions}><Button type="submit" variant="primary" disabled={busy}>{t("Save", "保存")}</Button></div>}
        </form>
      </Section>}

      {org && tab === "members" && <>
        <Section title={t("Members", "成员")} actions={canManage && actionButton("invitation")}>
          {!members.items && !members.error && <Skeleton className="h-20" />}
          {members.items?.length === 0 && empty(t("No members yet", "暂无成员"))}
          {!!members.items?.length && <SettingsTable label={t("Members", "成员")} columns={[nameLabel, roleLabel, actionsLabel]}>
            {members.items.map(member => {
              const editable = canManage && member.principal_id !== principal && member.role !== "owner" &&
                (org.role === "owner" || member.role === "member")
              const memberPath = path + "/members/" + segment(member.principal_id)
              return <tr key={member.principal_id}>
                <td><strong>{member.username}</strong></td>
                <td>{editable && org.role === "owner" ? <select aria-label={roleLabel + " · " + member.username}
                  value={member.role} disabled={busy} onChange={e => { void change(memberPath, { role: e.target.value }, "PATCH") }}>{roles()}</select> :
                  roleName(member.role)}</td>
                <td>{editable && <Button variant="ghost" size="sm" disabled={busy} onClick={() => remove(memberPath,
                  t("Remove member", "移除成员"), member.username, t("Remove", "移除"))}>{t("Remove", "移除")}</Button>}</td>
              </tr>
            })}
          </SettingsTable>}
        </Section>
        {canManage && <Section title={t("Invitations", "邀请记录")}>
          {!invitations.items && !invitations.error && <Skeleton className="h-16" />}
          {invitations.items?.length === 0 && empty(t("No invitations", "暂无邀请记录"))}
          {!!invitations.items?.length && <SettingsTable label={t("Invitations", "邀请记录")} columns={[nameLabel, roleLabel, t("Status", "状态"), actionsLabel]}>
            {invitations.items.map(inv => {
              const expired = !inv.accepted_at && !inv.revoked_at && Boolean(inv.expires_at) && Date.parse(inv.expires_at!) <= Date.now()
              return <tr key={inv.invitation_id}>
                <td><strong>{inv.username}</strong></td><td>{roleName(inv.role)}</td>
                <td>{inv.accepted_at ? t("Accepted", "已接受") : inv.revoked_at ? t("Revoked", "已撤回") : expired ? t("Expired", "已过期") : t("Pending", "待接受")}</td>
                <td>{!inv.accepted_at && !inv.revoked_at && !expired && (org.role === "owner" || inv.role === "member") &&
                  <Button variant="ghost" size="sm" disabled={busy} onClick={() => remove(path + "/invitations/" + segment(inv.invitation_id),
                    t("Revoke invitation", "撤回邀请"), inv.username, t("Revoke", "撤回"))}>{t("Revoke", "撤回")}</Button>}</td>
              </tr>
            })}
          </SettingsTable>}
        </Section>}
      </>}

      {org && tab === "teams" && <>
        <Section title={t("Teams", "团队")} actions={canManage && actionButton("team")}>
          {!teams.items && !teams.error && <Skeleton className="h-20" />}
          {teams.items?.length === 0 && <EmptyState icon={<Users />} title={t("No teams yet", "暂无团队")}
            description={t("Teams share access and default snapshots.", "团队可共用访问权限和默认快照。")} />}
          {!!teams.items?.length && <SettingsTable label={t("Teams", "团队")} columns={[teamName, roleLabel, actionsLabel]}>
            {teams.items.map(item => <tr key={item.team_id}>
              <td><strong>{item.name}</strong></td><td>{item.role ? roleName(item.role) : "—"}</td>
              <td><Button size="sm" variant={teamID === item.team_id ? "secondary" : "ghost"} onClick={() => setTeamID(item.team_id)}
                aria-pressed={teamID === item.team_id}>{t("View team", "查看团队")}</Button></td>
            </tr>)}
          </SettingsTable>}
        </Section>
        {team && <>
          <Section title={team.name} actions={canManageTeam && actionButton("membership")}>
            {canManage && <form className={catalog.form + " " + styles.organizationForm} key={team.team_id + team.name}
              onSubmit={submit(async data => { await actions.mutate(teamPath, { name: data.get("name") }, { method: "PATCH" }) })}>
              <label>{teamName}<input name="name" defaultValue={team.name} required maxLength={128} /></label>
              <div className={styles.organizationActions}>
                <Button type="submit" disabled={busy}>{t("Save", "保存")}</Button>
                <Button variant="ghost" disabled={busy} onClick={() => remove(teamPath, t("Delete team", "删除团队"),
                  team.name, t("Delete team", "删除团队"))}>{t("Delete team", "删除团队")}</Button>
              </div>
            </form>}
            {!teamMembers.items && !teamMembers.error && <Skeleton className="h-16" />}
            {teamMembers.items?.length === 0 && empty(t("No team members", "暂无团队成员"))}
            {!!teamMembers.items?.length && <SettingsTable label={t("Team members", "团队成员")} columns={[nameLabel, roleLabel, actionsLabel]}>
              {teamMembers.items.map(member => <tr key={member.principal_id}>
                <td><strong>{member.username}</strong></td><td>{roleName(member.role)}</td>
                <td>{canManageTeam && <Button variant="ghost" size="sm" disabled={busy} onClick={() => remove(
                  teamPath + "/members/" + segment(member.principal_id), t("Remove from team", "移出团队"), member.username,
                  t("Remove", "移除"))}>{t("Remove", "移除")}</Button>}</td>
              </tr>)}
            </SettingsTable>}
          </Section>
          {teamSettings?.(org, team, canManageTeam)}
        </>}
      </>}

      {org && tab === "keys" && <Section title={t("Organization keys", "组织密钥")}
        actions={canManage && actionButton("key")}>
        {canManage ? <>
          {!keys.items && !keys.error && <Skeleton className="h-20" />}
          {keys.items?.length === 0 && <EmptyState icon={<KeyRound />} title={t("No organization keys", "暂无组织密钥")}
            description={t("Create a key for scripts and integrations that access this organization.", "为访问本组织的脚本或集成创建密钥。")} />}
          {!!keys.items?.length && <SettingsTable label={t("Organization keys", "组织密钥")}
            columns={[nameLabel, accessLabel, t("Status", "状态"), actionsLabel]}>
            {keys.items.map(key => <tr key={key.token_id}>
              <td><strong>{key.label}</strong></td><td>{key.scope.access === "manage" ? t("Manage", "管理") : t("Read", "读取")}</td>
              <td><State value={key.revoked_at ? "revoked" : "active"} /></td>
              <td>{!key.revoked_at && <Button variant="ghost" size="sm" disabled={busy} onClick={() => remove(
                path + "/keys/" + segment(key.token_id), t("Revoke organization key", "撤销组织密钥"),
                t("Requests using this key will be rejected.", "撤销后，使用该密钥的请求将被拒绝。"),
                t("Revoke", "撤销"))}>{t("Revoke", "撤销")}</Button>}</td>
            </tr>)}
          </SettingsTable>}
        </> : empty(t("Organization keys", "组织密钥"),
          t("Organization owners and admins manage keys.", "只有组织所有者和管理员可以管理密钥。"))}
      </Section>}
      {org && tab === "defaults" && defaults?.(org)}
    </div>

    {(editor || receipt) && <Modal open busy={busy} onOpenChange={open => { if (!open) closeEditor() }}
      title={receipt?.title ?? names[editor!]} className={catalog.smallModal}
      footer={receipt ? <Button variant="primary" onClick={closeEditor}>{t("Done", "完成")}</Button> : <>
        <Button variant="ghost" disabled={busy} onClick={closeEditor}>{t("Cancel", "取消")}</Button>
        <Button variant="primary" type="submit" form="organization-editor" disabled={busy}>{editor === "membership" ?
          t("Save role", "保存角色") : names[editor!]}</Button>
      </>}>
      <Callout error={error} />
      {receipt ? <div className={catalog.form}>
        {receipt.value ? <>
          {receipt.label === t("Organization key", "组织密钥") && <p>{t("Copy this key now. Its secret is shown once.", "请现在复制密钥，原文只显示一次。")}</p>}
          <label>{receipt.label}<input readOnly value={receipt.value} onFocus={event => event.target.select()} /></label>
          <CopyValue value={receipt.value} caption={t("Copy", "复制")} />
        </> : <p>{t("The server did not return a secret.", "服务端未返回密钥原文。")}</p>}
      </div> : <form id="organization-editor" className={catalog.form} onSubmit={submit(saveEditor)}>
        {editor === "organization" && <label>{orgName}<input name="name" required maxLength={128} /></label>}
        {editor === "team" && <label>{teamName}<input name="name" required maxLength={128} /></label>}
        {editor === "invitation" && <>
          <label>{t("Username", "用户名")}<input name="username" required maxLength={128} /></label>
          {org?.role === "owner" && <label>{roleLabel}<select name="role">{roles()}</select></label>}
        </>}
        {editor === "membership" && <>
          <label>{t("Organization member", "组织成员")}<select name="member" required>
            <option value="">{t("Select member", "选择成员")}</option>
            {members.items?.map(member => <option value={member.principal_id} key={member.principal_id}>{member.username}</option>)}
          </select></label>
          <label>{roleLabel}<select name="role">{roles()}</select></label>
        </>}
        {editor === "key" && <>
          <label>{nameLabel}<input name="label" required maxLength={120} /></label>
          <label>{accessLabel}<select name="access"><option value="read">{t("Read", "读取")}</option>
            <option value="manage">{t("Manage", "管理")}</option></select></label>
        </>}
      </form>}
    </Modal>}
  </>
}
