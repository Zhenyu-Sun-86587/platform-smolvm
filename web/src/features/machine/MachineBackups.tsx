import { useState } from "react"
import type { Machine, Page } from "../../../../sdk/typescript/src/index"
import { machine as machinePath } from "../../../../sdk/typescript/src/index"
import type { BucketStorageStatus, MachineBackup, MachineBackupSchedule } from "../../../../sdk/typescript/src/machine-storage"
import type { Actions } from "../../main"
import { Callout, Section, State, str, time, useRemote } from "../../common"
import { Button } from "../../daytona/button"

type Props = { machine: Machine; revision: number; actions: Actions }

export function MachineBackups({ machine, revision, actions }: Props) {
  const root = machinePath(machine.machine_id) + "/backups"
  const [cursor, setCursor] = useState("")
  const requestPath = cursor ? root + "?" + new URLSearchParams({ cursor }) : root
  const schedule = useRemote<MachineBackupSchedule>(root + "/schedule", revision)
  const page = useRemote<Page<MachineBackup>>(requestPath, revision)

  function newSchedule() {
    actions.dialog({
      title: "Set backup schedule",
      fields: [
        { name: "interval", type: "number", label: "Interval in seconds", min: 1, value: schedule.data?.interval_seconds },
        { name: "cron", label: "Five-field cron (UTC)", value: schedule.data?.cron },
        { name: "retention", type: "number", label: "Retention in seconds", min: 1, required: true,
          value: schedule.data?.retention_seconds || 86400 },
      ],
      act: values => {
        const interval = str(values, "interval")
        const cron = str(values, "cron").trim()
        if (Boolean(interval) === Boolean(cron)) throw new Error("Enter one interval or cron expression.")
        return actions.mutate(root + "/schedule", {
          ...(interval ? { interval_seconds: Number(interval) } : { cron }),
          retention_seconds: Number(str(values, "retention")),
        }, { method: "PUT" })
      },
    })
  }

  function restore(backup: MachineBackup) {
    actions.dialog({
      title: "Restore backup on this machine",
      description: backup.includes_ram ? "Replace the current machine state with its saved disks and RAM. Conflicting writable disks may be replaced with restored copies." :
        "Replace the current disks and cold-start the machine.",
      submit: "Restore", destructive: true,
      act: () => actions.mutate(root + "/" + encodeURIComponent(backup.backup_id) + "/restore", {
        expected_generation: machine.binding_generation, confirm: true,
      }, { revision: machine.revision }),
    })
  }

  return <>
    <Section title="Backup schedule">
      <Callout error={schedule.error} />
      {schedule.data && <>
        <p>{schedule.data.enabled ? (schedule.data.cron ? "Cron " + schedule.data.cron + " UTC" :
          "Every " + schedule.data.interval_seconds + " seconds") : "Off"}</p>
        {schedule.data.enabled && <p>Next run {time(schedule.data.next_at)} · Retain for {schedule.data.retention_seconds} seconds</p>}
        <Button type="button" onClick={newSchedule}>Set schedule</Button>
        {schedule.data.enabled && <Button type="button" variant="outline" onClick={() => actions.dialog({
          title: "Clear backup schedule", submit: "Clear",
          act: () => actions.mutate(root + "/schedule", {}, { method: "DELETE" }),
        })}>Clear schedule</Button>}
      </>}
    </Section>
    <Section title="Machine backups" actions={<Button type="button" onClick={() => actions.dialog({
      title: "Capture full StatePoint",
      description: "Save this machine’s disks and RAM.",
      submit: "Capture",
      act: () => actions.mutate(root, { kind: "statepoint", expected_generation: machine.binding_generation }, { revision: machine.revision }),
    })}>Capture backup</Button>}>
      <Callout error={page.error} />
      {page.data?.items.length === 0 && <p>No backups yet.</p>}
      {page.data && page.data.items.length > 0 && <table>
        <thead><tr><th>Created</th><th>Contents</th><th>State</th><th>Actions</th></tr></thead>
        <tbody>{page.data.items.map(item => <tr key={item.backup_id}>
          <td>{time(item.created_at)}</td>
          <td>{item.includes_ram ? "Full StatePoint · RAM and disks" : "Disks"}{item.disks?.length ? " · " + item.disks.length + " disks" : ""}</td>
          <td><State value={item.state} />{item.failure?.message && <p>{item.failure.message}</p>}</td>
          <td><a href={"#/operations/" + encodeURIComponent(item.operation_id)}>Operation</a>
            {item.state === "ready" && <>
              <Button type="button" variant="outline" onClick={() => restore(item)}>Restore</Button>
              <Button type="button" variant="outline" onClick={() => actions.dialog({
                title: "Delete backup", submit: "Delete", destructive: true,
                act: () => actions.mutate(root + "/" + encodeURIComponent(item.backup_id), {},
                  { method: "DELETE", revision: item.revision }),
              })}>Delete</Button>
            </>}
          </td>
        </tr>)}</tbody>
      </table>}
      {cursor && <Button type="button" variant="outline" onClick={() => setCursor("")}>First page</Button>}
      {page.data?.next_cursor && <Button type="button" variant="outline" onClick={() => setCursor(page.data?.next_cursor ?? "")}>Next page</Button>}
    </Section>
  </>
}

export function MachineStorage({ machine, revision, actions }: Props) {
  const path = machinePath(machine.machine_id) + "/storage"
  const storage = useRemote<BucketStorageStatus>(path, revision)
  const current = storage.data
  if (storage.error) return <Callout error={storage.error} />
  if (!current) return null

  function configure(body: { backend: "bucket" | "file" } | { sync: true }) {
    return actions.mutate(path, { ...body, expected_generation: machine.binding_generation }, {
      method: "PUT", revision: machine.revision,
    })
  }

  return <Section title="Block storage">
    <p>{current.backend === "bucket" ? "Bucket Storage" : "Local file"} · {current.unsynced ? "Unsynced changes" : current.durability}</p>
    {current.last_remote_commit && <p>Last remote commit {time(current.last_remote_commit)}</p>}
    {current.attempt_id && <p>Attempt <code>{current.attempt_id}</code></p>}
    {current.bucket_supported ? <>
      {current.backend === "bucket" && <Button type="button" variant="outline" onClick={() => actions.dialog({
        title: "Sync Bucket Storage", submit: "Sync", act: () => configure({ sync: true }),
      })}>Sync</Button>}
      <Button type="button" variant="outline" onClick={() => actions.dialog({
        title: current.backend === "bucket" ? "Change to local file storage" : "Change to Bucket Storage",
        submit: "Change storage", act: () => configure({ backend: current.backend === "bucket" ? "file" : "bucket" }),
      })}>Change backend</Button>
    </> : <p>Bucket Storage is unavailable on this Worker.</p>}
  </Section>
}
