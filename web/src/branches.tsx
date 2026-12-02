import { t } from "./i18n"
import { machineCLIArg } from "./display"
import { useEffect, useState } from "react"
import { Box, GitBranch, GitFork } from "lucide-react"
import type { Machine } from "../../sdk/typescript/src/index"
import { api, segment, useCollection } from "./api"
import { bundleBound, Callout, fullStateBlock, label, machinePowerState, Section, State } from "./common"
import { WorkspaceGuide } from "./features/machine/WorkspaceGuide"
import { machineHref } from "./routes"
import { Button } from "./daytona/button"
import { canForkMachine, ForkMachineDialog } from "./workspace-actions"
import type { Actions } from "./main"

type Edge = {
  parent_machine_id: string
  child_machine_id: string
  kind: string
  status: string
  observed_at?: string
}
type Graph = { edges: Edge[]; errors: unknown[] }
async function readFamily(id: string, signal: AbortSignal): Promise<Graph> {
  const queue = [id],
    seen = new Set(queue),
    edges = new Map<string, Edge>(),
    errors: unknown[] = []
  for (let i = 0; i < queue.length; i++) {
    try {
      const page = await api.get<{ items: Edge[] }>("machines/" + segment(queue[i]) + "/dependencies", signal)
      for (const edge of page.items) {
        edges.set(JSON.stringify(edge), edge)
        for (const neighbor of [edge.parent_machine_id, edge.child_machine_id]) {
          if (!seen.has(neighbor)) {
            seen.add(neighbor)
            queue.push(neighbor)
          }
        }
      }
    } catch (error) {
      if (signal.aborted) throw error
      errors.push(error)
    }
  }
  return { edges: [...edges.values()], errors }
}
export function Branches({
  machine,
  actions,
  revision,
}: {
  machine: Machine
  actions: Actions
  revision: number
}) {
  const [graph, setGraph] = useState<Graph>()
  const power = machinePowerState(machine)
  const native = bundleBound(machine)
  const canCapture = power === "running" || power === "standby"
  const independent = native ? fullStateBlock(machine, "state.independent_fork") : undefined
  const batch = native ? fullStateBlock(machine, "state.fork_batch") : undefined
  const live = machine.capabilities?.live_fork
  const canLive = power === "running" && (native ? live?.supported === true : live?.supported !== false)
  const names = useCollection<Machine>("machines", revision)
  useEffect(() => {
    const abort = new AbortController()
    readFamily(machine.machine_id, abort.signal)
      .then((result) => {
        if (!abort.signal.aborted) setGraph(result)
      })
      .catch((error) => {
        if (!abort.signal.aborted) setGraph({ edges: [], errors: [error] })
      })
    return () => abort.abort()
  }, [machine.machine_id, revision])
  const lookup = new Map(names.items?.map((m) => [m.machine_id, m]))
  lookup.set(machine.machine_id, machine)
  const outgoing = new Map<string, Map<string, Edge[]>>(),
    children = new Set<string>()
  for (const e of graph?.edges ?? []) {
    const family = outgoing.get(e.parent_machine_id) ?? new Map<string, Edge[]>()
    family.set(e.child_machine_id, [...(family.get(e.child_machine_id) ?? []), e])
    outgoing.set(e.parent_machine_id, family)
    children.add(e.child_machine_id)
  }
  const roots = [...outgoing.keys()].filter((id) => !children.has(id))
  if (!roots.length) roots.push(machine.machine_id)
  function node(id: string, edges: Edge[], ancestors: Set<string>) {
    const m = lookup.get(id),
      current = id === machine.machine_id,
      cycle = ancestors.has(id)
    const next = new Set(ancestors).add(id),
      family = outgoing.get(id)
    return (
      <li key={id}>
        <div className={"branch-node" + (current ? " current" : "")}>
          <span className="machine-icon">{edges.length ? <GitBranch size={17} /> : <Box size={17} />}</span>
          <div>
            <a href={machineHref(id, "forks")}>{m?.name ?? t("Deleted machine", "已删除机器")}</a>
            {current && <em>{t("Current")}</em>}
          </div>
          {m && <State value={machinePowerState(m)} />}
        </div>
        {edges.length > 0 && (
          <div className="edge-info">
            {edges.map((e, i) => (
              <span key={i}>
                {e.kind === "logical_origin"
                  ? t("Logical origin")
                  : e.kind === "live_branch_resource"
                    ? t("Native storage dependency")
                    : label(e.kind)}{" "}
                · {label(e.status)}
              </span>
            ))}
          </div>
        )}
        {!cycle && family && <ul>{[...family].map(([child, e]) => node(child, e, next))}</ul>}
      </li>
    )
  }
  const [forkOpen, setForkOpen] = useState(false)
  const forkable = canForkMachine(machine)
  if (graph && graph.edges.length === 0 && graph.errors.length === 0) {
    const forkCommand = native && independent === undefined ? "sandboxctl machines live-fork " + machineCLIArg(machine.name) + " child-name"
      : "sandboxctl machines fork " + machineCLIArg(machine.name) + " child-name" + (native ? " --require-independent" : "")
    return <>
      <WorkspaceGuide label={t("No forks")} title={t("Branch this machine")}
        description={t("Create 1 or more independent machines from this execution. The optimal memory engine is chosen automatically.")}
        actions={<Button disabled={!forkable} title={independent} onClick={() => setForkOpen(true)}><GitFork />{t("Fork")}</Button>}
        commands={[t("# Fork this machine into a new one"), forkCommand,
          "", t("# Show parent and children"), "sandboxctl machines dependencies " + machineCLIArg(machine.name)]} />
      <ForkMachineDialog machine={machine} actions={actions} open={forkOpen} onOpenChange={setForkOpen} />
    </>
  }
  return (
    <Section
      title={t("Forks")}
      actions={
        <>
          <Button size="sm" disabled={!forkable} title={independent ?? batch ?? live?.message ?? undefined}
            onClick={() => setForkOpen(true)}><GitFork />{t("Fork…")}</Button>
          <ForkMachineDialog machine={machine} actions={actions} open={forkOpen} onOpenChange={setForkOpen} />
        </>
      }
    >
      <Callout error={names.error} />
      {graph?.errors.map((e, i) => <Callout key={i} error={e} />)}
      {graph?.edges.length ? (
        <div className="tree-canvas">
          <ul className="branch-tree">{roots.map((id) => node(id, [], new Set()))}</ul>
        </div>
      ) : !graph && <p className="empty" role="status">{t("Loading branch tree…")}</p>}
      {Boolean(graph?.edges.length) && <div className="tree-note">
        <GitBranch size={15} /> {t("Logical origin records ancestry. An active native storage dependency keeps the parent’s backing storage in use.")} </div>}
    </Section>
  )
}
