import { useState } from "react"
import type { FormEvent } from "react"
import type { Machine } from "../../../../sdk/typescript/src"
import type { Actions } from "../../main"
import { friendlyText } from "../../display"
import { Callout } from "../../common"
import { guestWorkspace } from "../../guest-workspace"
import { t } from "../../i18n"
import { Button, Modal } from "../../ui"
import styles from "../../automations.module.css"

const schedules = [
  ["manual", "Manual trigger"], ["*/15 * * * *", "Every 15 minutes"], ["0 * * * *", "Hourly"],
  ["0 0 * * *", "Daily"], ["custom", "Custom cron"],
]

export function NewAutomation({ machines, machineId, actions, close, saved }: {
  machines: Machine[]; machineId?: string; actions: Actions; close: () => void; saved: () => void
}) {
  const [name, setName] = useState("")
  const [schedule, setSchedule] = useState("manual")
  const [kind, setKind] = useState("shell")
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>()
  const [scriptPath, setScriptPath] = useState<string>()
  const [command, setCommand] = useState("uptime && df -h /")
  const [script, setScript] = useState('console.log(new Date().toISOString(), "healthy")\n')
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy) return
    const form = new FormData(event.currentTarget)
    setBusy(true)
    setError(undefined)
    try {
      await actions.mutate("automations", {
        machine_id: form.get("machine"), name: name.trim(), description: form.get("description"),
        schedule: schedule === "custom" ? String(form.get("cron")).trim() : schedule,
        command: kind === "shell" ? command : "", script_content: kind === "script" ? script : "",
        script_path: kind === "script" ? form.get("script_path") : "", enabled: true,
      })
      saved()
    } catch (problem) { setError(problem) } finally { setBusy(false) }
  }
  return <Modal open busy={busy} onOpenChange={open => { if (!open) close() }} title={t("New automation")}
    footer={<><Button disabled={busy} onClick={close}>{t("Cancel")}</Button><Button type="submit" form="automation-create" variant="primary" disabled={busy || !machines.length}>{busy ? t("Saving…") : t("Create automation")}</Button></>}>
    <form className={styles.createForm} id="automation-create" onSubmit={submit}>
      <label className="field">{t("Target machine")}<select name="machine" aria-label={t("Target machine")} required defaultValue={machineId || machines[0]?.machine_id}>
        {!machines.length && <option value="">{t("Create a machine first")}</option>}
        {machines.map(machine => <option key={machine.machine_id} value={machine.machine_id}>{friendlyText(machine.name)}</option>)}
      </select></label>
      <label className="field">{t("Automation name")}<input required name="name" maxLength={128} placeholder="nightly-healthcheck" value={name} onChange={e => setName(e.target.value)} /></label>
      <label className="field">{t("Description")}<input maxLength={4096} name="description" /></label>
      <label className="field">{t("Schedule")} (UTC)<select name="schedule" aria-label={t("Schedule")} value={schedule} onChange={e => setSchedule(e.target.value)}>{schedules.map(([value, title]) =>
        <option value={value} key={value}>{t(title)}{!["manual", "custom"].includes(value) && " · " + value}</option>)}</select></label>
      {schedule === "custom" && <label className="field">{t("Cron expression")}<input required name="cron" placeholder="0 3 * * *" /></label>}
      <label className="field">{t("Run")}<select name="kind" aria-label={t("Run")} value={kind} onChange={e => setKind(e.target.value)}><option value="shell">{t("Shell command")}</option><option value="script">TypeScript · .run.ts</option></select></label>
      {kind === "script" && <label className="field">{t("Script path")}<input required name="script_path" value={scriptPath ?? guestWorkspace + "/" + (name || "healthcheck") + ".run.ts"} onChange={e => setScriptPath(e.target.value)} /></label>}
      <label className="field">{kind === "shell" ? t("Command") : t("Script content")}<textarea required rows={3} spellCheck={false} value={kind === "shell" ? command : script}
        onChange={e => kind === "shell" ? setCommand(e.target.value) : setScript(e.target.value)} /></label>
      <Callout error={error} />
    </form>
  </Modal>
}
