import { useState } from "react"
import type { Machine, MigrationMilestones, MigrationPrecopySummary, MigrationStatus, Operation, Worker } from "../../../../sdk/typescript/src/index"
import { machine as machinePath, terminalStates } from "../../../../sdk/typescript/src/index"
import type { EnvironmentRevision } from "../../../../sdk/typescript/src/environment"
import { useCollection } from "../../api"
import { bundleBound, Callout, Details, label, machinePowerState, Section, segment, State, str, useRemote } from "../../common"
import { Button } from "../../daytona/button"
import type { Actions } from "../../main"
import { operationHref, operationOutcome, useOperation } from "../operations/OperationResults"

type Props = { machine: Machine; actions: Actions; revision: number }

const milestoneSteps: { key: keyof MigrationMilestones; title: string; group: "service" | "cleanup" }[] = [
  { key: "activated", title: "Activated", group: "service" },
  { key: "guest_ready", title: "Guest ready", group: "service" },
  { key: "network_ready", title: "Network ready", group: "service" },
  { key: "cleanup_pending", title: "Cleanup pending", group: "cleanup" },
  { key: "completed", title: "Completed", group: "cleanup" },
]

function formatBytes(bytes?: number) {
  if (typeof bytes !== "number" || !Number.isFinite(bytes)) return "—"
  if (bytes >= 2 ** 30) return `${(bytes / 2 ** 30).toFixed(2)} GiB`
  if (bytes >= 2 ** 20) return `${(bytes / 2 ** 20).toFixed(1)} MiB`
  if (bytes >= 1024) return `${(bytes / 1024).toFixed(1)} KiB`
  return `${bytes} B`
}

export function MachineMigration({ machine, actions, revision }: Props) {
  const [submitted, setSubmitted] = useState<{ machineId: string; operationId: string }>()
  const root = machinePath(machine.machine_id) + "/migrations"
  const source = machine.worker_id || machine.binding?.worker_id
  const workers = useCollection<Worker>(source ? "workers" : "", revision)
  const targets = workers.items?.filter(worker =>
    worker.worker_id !== source && worker.desired_mode === "active" && worker.enrollment_status !== "revoked",
  )
  const power = machinePowerState(machine)
  const live = power === "running" && !machine.live_compute_growth
  const knownMigration = submitted?.machineId === machine.machine_id ? submitted.operationId : undefined
  const operationId = machine.operation_id || knownMigration
  const current = useOperation(operationId, revision)
  const migration = current?.item?.kind === "machine_migrate" ? current.item : undefined
  const recovering = migration?.state === "recovery_required"
  const pending = Boolean(knownMigration && (!migration || !terminalStates.has(migration.state)))
  const blocked = !source || !bundleBound(machine) ? "Migration requires a managed machine with a known source Worker."
    : recovering ? "Reconcile the original migration before starting another."
    : machine.operation_id || pending ? "Wait for the active machine operation."
    : !["running", "stopped", "hibernated"].includes(power) ? "Migration requires a running, stopped, or hibernated machine."
    : undefined

  function start() {
    if (!targets?.length || blocked) return
    actions.dialog({
      title: "Migrate machine",
      description: "Live migration pre-copies active RAM before briefly pausing the source (~200 ms). Cold migration starts a fresh execution on the target Worker.",
      submit: "Start migration",
      fields: [
        { name: "target", label: "Target Worker", value: targets[0].worker_id, required: true,
          options: targets.map(worker => ({ value: worker.worker_id, label: worker.name && worker.name !== worker.worker_id ? worker.name + " · " + worker.worker_id : worker.worker_id })) },
        { name: "mode", label: "Migration mode", value: live ? "live" : "cold", options: [
          { value: "live", label: "Live · pre-copy RAM & brief cutover", disabled: !live },
          { value: "cold", label: "Cold · start fresh on target" },
        ], note: live ? "The Workers verify target compatibility and stream dirty RAM pages before cutover." :
          "Live migration requires a running source with Live Compute Growth disabled." },
      ],
      act: async form => {
        const item = await actions.mutate(root, {
          target_worker_id: str(form, "target"), mode: str(form, "mode"),
        }, { revision: machine.revision })
        setSubmitted({ machineId: machine.machine_id, operationId: item.operation_id })
        return item
      },
    })
  }

  return <Section title="Worker migration" actions={<Button type="button" disabled={Boolean(blocked) || !targets?.length} onClick={start}>Migrate machine</Button>}>
    {source && <p>Current Worker <code>{source}</code></p>}
    {blocked && <p role="status">{blocked}</p>}
    <Callout error={workers.error} />
    {source && !workers.error && !workers.items && <p role="status">Loading target Workers…</p>}
    {targets?.length === 0 && <p>No other active Workers are registered.</p>}
    <Callout error={current?.error} />
    {(migration || operationId === knownMigration) && operationId &&
      <p><a href={operationHref(operationId)}>View migration operation</a>
        {current?.error ? " · Unable to refresh operation" : migration && <> · {operationOutcome(migration)}</>}</p>}
    {migration && <MigrationJournal item={migration} revision={revision} />}
  </Section>
}

type MigrationJournalStatus = MigrationStatus & {
  boot_environment?: {
    revision: EnvironmentRevision
    execution: { instance_id: string; incarnation_id: string; execution_epoch: number }
  }
}

export function useMigrationJournal(item: Operation, revision: number) {
  const path = item.kind === "machine_migrate" && item.machine_id
    ? machinePath(item.machine_id) + "/migrations/" + segment(item.operation_id)
    : ""
  const journal = useRemote<MigrationJournalStatus>(path, revision + item.revision)
  const confirmed = item.result?.migration_id === item.operation_id ? item.result as unknown as MigrationJournalStatus : undefined
  return { data: journal.data ?? confirmed, error: journal.error }
}

function MigrationJournal({ item, revision }: { item: Operation; revision: number }) {
  const journal = useMigrationJournal(item, revision)
  return <MigrationJournalDetails {...journal} />
}

function MigrationMilestonesPanel({ data }: { data: MigrationJournalStatus }) {
  const milestones = data.milestones
  const hasAnyMilestone = Boolean(milestones && Object.values(milestones).some(v => typeof v === "number" && v > 0))
  if (!hasAnyMilestone && !data.target_available) return null
  const baseTs = milestones?.owner_committed || milestones?.activated || 0
  return <div className="stack" style={{ marginTop: 12 }}>
    <div className="row" style={{ flexWrap: "wrap", gap: 8 }}>
      <strong>Migration milestones</strong>
      {data.target_available ? (
        <span className="state good"><i aria-hidden="true" />
          Target live{typeof data.target_available_ms === "number" ? ` (${data.target_available_ms} ms)` : ""}
        </span>
      ) : data.phase !== "aborted" && (
        <span className="state pending"><i aria-hidden="true" />Switching to target…</span>
      )}
      {typeof data.cleanup_completed_ms === "number" ? (
        <span className="state neutral"><i aria-hidden="true" />Source cleanup done ({data.cleanup_completed_ms} ms)</span>
      ) : data.target_available && data.phase !== "completed" && (
        <span className="state info"><i aria-hidden="true" />Background source cleanup running</span>
      )}
    </div>
    <div className="rows" aria-label="Migration milestone stages">
      {milestoneSteps.map(step => {
        const ts = milestones?.[step.key]
        const reached = Boolean(ts && ts > 0)
        const delta = reached && baseTs > 0 && ts! >= baseTs ? `+${ts! - baseTs} ms` : undefined
        return <div className="row" key={step.key}>
          <State value={reached ? "ready" : "pending"} />
          <strong>{step.title}</strong>
          <span className="subtle">{step.group === "service" ? "Service availability" : "Background cleanup"}</span>
          {delta && <code>{delta}</code>}
        </div>
      })}
    </div>
    {data.cleanup_error && <div className="callout" role="alert">
      <strong>Source cleanup warning ({data.cleanup_error.code})</strong>
      <span>{data.cleanup_error.message}</span>
    </div>}
  </div>
}

function MigrationPrecopyPanel({ precopy }: { precopy: MigrationPrecopySummary }) {
  const rounds = precopy.rounds ?? []
  return <details className="disclosure" style={{ marginTop: 12 }} open={rounds.length > 0}>
    <summary>
      RAM pre-copy · {precopy.completed ? label(precopy.stop_reason ?? "converged") : label(precopy.stop_reason ?? "incomplete")}
      {rounds.length > 0 && ` (${rounds.length} ${rounds.length === 1 ? "round" : "rounds"}, ${formatBytes(precopy.total_wire_bytes)})`}
    </summary>
    <Details value={{
      status: precopy.completed ? "Completed" : "Fallback / Incomplete",
      stop_reason: precopy.stop_reason ? label(precopy.stop_reason) : undefined,
      ...(precopy.fallback_reason ? { fallback_reason: precopy.fallback_reason } : {}),
      rounds: rounds.length,
      wire_transferred: formatBytes(precopy.total_wire_bytes),
      precopy_duration: typeof precopy.total_ms === "number" ? `${precopy.total_ms} ms` : undefined,
    }} />
    {rounds.length > 0 && <div className="rows" style={{ marginTop: 8 }}>
      {rounds.map(round => <div className="row" key={round.round}>
        <strong>Round {round.round}</strong>
        {typeof round.dirty_pages === "number" && <span>{round.dirty_pages.toLocaleString()} dirty pages</span>}
        {typeof round.wire_chunks === "number" && <span>{round.wire_chunks} chunks</span>}
        <span>{formatBytes(round.wire_bytes)}</span>
        {typeof round.round_ms === "number" && <code>{round.round_ms} ms</code>}
      </div>)}
    </div>}
  </details>
}

export function MigrationJournalDetails({ data, error }: { data?: MigrationJournalStatus; error?: unknown }) {
  const scope = data?.phase === "aborted" ? "Migration aborted"
    : data && ["preparing", "inspect_source"].includes(data.phase) ? "Awaiting Worker verification"
    : data?.connections === "isolated" ? "Isolated. Re-establish Guest relay sessions on the target."
    : data?.connections === "reconnect" ? "Reconnect. Existing connections require a new session."
    : data?.connections ? label(data.connections) : "Awaiting Worker verification"
  return <>
    <Callout error={error} />
    {data ? <>
      <Details value={{
        mode: label(data.mode),
        source_worker: data.source_worker_id,
        target_worker: data.target_worker_id,
        journal_phase: label(data.phase),
        owner_decision: label(data.decision),
        source_owner_epoch: data.expected_owner_epoch,
        target_owner_epoch: data.target_owner_epoch,
        ...(data.capture_id ? { capture_id: data.capture_id } : {}),
        connection_scope: scope,
        downtime: typeof data.pause_ms === "number" ? data.pause_ms.toLocaleString() + " ms measured" :
          data.phase === "aborted" ? "Unmeasured" : data.mode === "cold" ? "Unmeasured. The target starts a new execution." :
          "Awaiting a measured source pause",
      }} />
      <MigrationMilestonesPanel data={data} />
      {data.precopy?.attempted && <MigrationPrecopyPanel precopy={data.precopy} />}
      {data.boot_environment && <Details value={{
        applied_target_boot_environment_revision: data.boot_environment.revision,
        target_boot_execution: data.boot_environment.execution,
      }} />}
      {data.cancel_requested && <p role="status">Cancellation requested. Follow the journal for the source and target decisions.</p>}
      {data.error && <div className="callout" role="alert">
        <strong>{data.error.code}</strong><span>{data.error.message}</span>
        {data.error.reason_code && <span>{data.error.reason_code}</span>}
        {data.error.retry && <span>Retry {label(data.error.retry)}</span>}
      </div>}
    </> : !error && <p role="status">Loading the migration journal…</p>}
  </>
}
