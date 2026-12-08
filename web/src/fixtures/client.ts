import { guestWorkspace } from "../guest-workspace"
import { Client, PlatformError } from "../../../sdk/typescript/src/index"
import type {
  Capability, Control, CreateMachine, GuestFileEntry, Machine, MachineMetrics, MachineNetwork, Operation, PowerState,
  PrivateNetwork, RuntimeProfile, Service, SystemMetrics, Volume,
} from "../../../sdk/typescript/src/index"

const epoch = "fixture-console"
const observed = "2026-11-25T15:00:00Z"
const atlas = "fixture-atlas"
const cedar = "fixture-cedar"
const fork = "fixture-fork"
const supported: Capability = { supported: true, status: "supported" }
const capabilities: Record<string, Capability> = {
  "boot.system": supported,
  "boot.live_compute_growth": supported,
  "state.independent_fork": supported,
  "state.capture_vm": supported,
  "state.checkpoint": supported,
  "state.clone_vm": supported,
  "state.restore_vm": supported,
  "state.standby": supported,
  "state.hibernate": supported,
  "files.list": supported,
  "files.read": { ...supported, constraints: { max_bytes: 67108864, transport: "native_agent" } },
  "files.write": { ...supported, constraints: { max_bytes: 67108864, transport: "native_agent" } },
  "files.preview": { ...supported, constraints: { max_bytes: 262144, transport: "native_agent" } },
  "files.edit": { ...supported, constraints: { max_bytes: 262144, transport: "native_agent" } },
}
const names: Record<string, string> = { [atlas]: "atlas-dev", [fork]: "atlas-dev-fork", [cedar]: "cedar-lab" }
const network: PrivateNetwork = { network_id: "fixture-private", runtime_instance_id: "fixture-worker", cidr: "10.80.0.0/24" }
const atlasNetwork: MachineNetwork = {
  network_id: network.network_id, mode: "fixed_internal", state: "reserved",
  attachment_id: "fixture-atlas-network", private_ipv4: "10.80.0.12",
  dns_name: "atlas-dev.fixture.internal",
}
const control: Control & { runtime_ready: boolean; principal: { username: string } } = {
  control_epoch: epoch, runtime_ready: true, default_boot_mode: "system",
  principal: { username: "Taylor" }, runtime_version: "Fixture", capabilities,
}
const profile: RuntimeProfile = {
  runtime_instance_id: network.runtime_instance_id, runtime_bundle_id: "fixture-runtime", state_reader_id: "fixture-reader",
  status: "registered", verification_status: "verified", security_status: "verified", boot_profiles: ["system", "oci"],
  running_bindings: 2, standby_bindings: 0, hibernated_bindings: 0, bundle_binding_refs: 3,
  bundle_snapshot_refs: 0, capabilities,
}
const fixtureTemplate = {
  template_id: "fixture-linux", name: "Debian", version: 1, guest_release: "Debian",
  spec: { boot_mode: "system" }, image_digest: "fixture", root_disk_bytes: 32 * 1024 ** 3,
}
const platform = { active_access_holds: 0, wake_waiters: 0, operations_by_state: {} }
const emptyPaths = new Set([
  "backups", "backups/policies", "client-certificates", "operations", "restores", "snapshots", "ssh-keys", "tokens", "volumes", "warm-pool", "workers",
])
const emptyMachinePaths = new Set([
  "backups", "checkpoints", "dependencies", "desktop-sessions", "execs", "leases", "snapshots", "tasks", "volume-attachments",
])
const stoppedScenes = new Set(["04", "15", "19", "21", "22", "23", "24", "25", "26", "27", "28", "29"])
const desktopRegionalScenes = new Set(["02", "03", "04", "15", "19", "36"])
const mobileRegionalScenes = new Set(["41", "42", "43", "44", "45"])
const namedPowers: Record<string, PowerState> = { standby: "standby", hibernated: "hibernated", unknown: "unknown" }
const fixtureFiles: GuestFileEntry[] = [
  { name: "projects", type: "directory", size: 4096 },
  { name: "README.md", type: "file", size: 36 },
  { name: "app-config.json", type: "file", size: 215 },
  { name: "sample.bin", type: "file", size: 4 },
]

const fixtureRoot: GuestFileEntry[] = [
  { name: "bin", type: "directory", size: 4096 },
  { name: "boot", type: "directory", size: 4096 },
  { name: "dev", type: "directory", size: 4096 },
  { name: "etc", type: "directory", size: 4096 },
  { name: "home", type: "directory", size: 4096 },
  { name: "lib", type: "directory", size: 4096 },
  { name: "media", type: "directory", size: 4096 },
  { name: "mnt", type: "directory", size: 4096 },
  { name: "opt", type: "directory", size: 4096 },
  { name: "proc", type: "directory", size: 0 },
  { name: "root", type: "directory", size: 4096 },
  { name: "run", type: "directory", size: 4096 },
  { name: "srv", type: "directory", size: 4096 },
  { name: "sys", type: "directory", size: 0 },
  { name: "tmp", type: "directory", size: 4096 },
  { name: "usr", type: "directory", size: 4096 },
  { name: "var", type: "directory", size: 4096 },
]

function fixtureMachine(id: string, state: PowerState, name = names[id] ?? "example-machine", guestUnavailable = false): Machine {
  const resources = { cpu_count: id === cedar ? 2 : 1, memory_mib: 4096, storage_gib: 32 }
  const guest = state === "running" && !guestUnavailable ? "ready" : "unavailable"
  return {
    machine_id: id, name, revision: 1, binding_generation: 1, ready: guest === "ready",
    boot_mode: "system", desktop_profile: "software-vnc-v1", template_id: fixtureTemplate.template_id,
    runtime_instance_id: network.runtime_instance_id, power_state: state, observed_state: state,
    desired_power: state, availability: state === "running" ? "available" : "unavailable",
    observed_at: observed, last_user_activity_at: observed, resources, spec: { resources },
    health: { vm: state, guest_management: guest, workload: guest, network_identity: guest, services: "unknown" },
    guest_management_status: guest, binding: {
      binding_id: id + "-binding", execution_epoch: 1, incarnation_id: id + "-execution",
      runtime_instance_id: network.runtime_instance_id, runtime_bundle_id: "fixture-runtime",
    },
    capabilities: guestUnavailable
      ? { ...capabilities, "files.list": { supported: false, status: "unsupported", reason_code: "GUEST_FILE_TRANSFER_UNSUPPORTED" } }
      : capabilities,
  }
}

const json = (data: unknown, status = 200) => Response.json(data, { status })
const page = (items: unknown[], next_cursor?: string) => json({ items, next_cursor })

function delay(signal?: AbortSignal | null) {
  return new Promise<never>((_, reject) => {
    signal?.throwIfAborted()
    signal?.addEventListener("abort", () => reject(signal.reason), { once: true })
  })
}

export class FixtureClient extends Client {
  private project = { configured: false, api_key_configured: false, webhook_secret_configured: false, base_url: "" }
  private machineRows: Machine[]
  private jobs: { enabled: boolean; id: string; machine_id: string; name: string; entry_path: string; generation: number; state: string }[] = []
  private shells: { exec_id: string; machine_id: string; state: string; tty: boolean }[] = []
  private creates = new Map<string, { operation: Operation; request: CreateMachine; reads: number }>()
  private diskOperations = new Map<string, Operation>()
  private fixtureVolumes = new Map<string, Volume>()

  constructor(private readonly scene: string) {
    super(location.origin)
    const state = namedPowers[scene] ?? (stoppedScenes.has(scene) ? "stopped" : "running")
    const ids = scene === "empty" ? []
      : mobileRegionalScenes.has(scene) ? [atlas, fork, cedar]
        : scene === "46" ? [atlas, fork]
          : scene === "01" || desktopRegionalScenes.has(scene) ? [atlas, cedar]
            : [atlas]
    this.machineRows = ids.map(id => {
      const machine = fixtureMachine(id, state, undefined, scene === "guest-unavailable" || scene === "files-unavailable")
      if (scene === "22" && id === atlas) {
        machine.network = { network_id: atlasNetwork.network_id, mode: atlasNetwork.mode }
      }
      return machine
    })
  }

  private fixtureServices(machine: Machine): Service[] {
    const shared = { machine_id: machine.machine_id, revision: 1, enabled: true }
    if (this.scene === "22") return [{
      ...shared, service_id: "fixture-http", name: "Application", protocol: "https", guest_port: 8000,
      public_host: "atlas-dev.sandbox.example",
      observation: { status: "unknown", scope: "configuration", stage: "configuration", service_revision: 1 },
    }]
    if (this.scene === "30") return [
      { ...shared, service_id: "fixture-ssh", name: "SSH", protocol: "ssh", guest_port: 22 },
      { ...shared, service_id: "fixture-vnc", name: "Desktop", protocol: "vnc", guest_port: 5900 },
    ]
    return []
  }

  private create(init: RequestInit) {
    const key = new Headers(init.headers).get("Idempotency-Key")
    if (!key) throw new PlatformError(400, { code: "FIXTURE_MISSING_INTENT" })
    const existing = this.creates.get(key)
    if (existing) return json(existing.operation, 202)
    const request = JSON.parse(String(init.body)) as CreateMachine
    const id = "fixture-operation-" + (this.creates.size + 1)
    const operation: Operation = {
      operation_id: id, control_epoch: epoch, kind: "create", stage: "accepted",
      state: "queued", effect: "none", revision: 1, created_at: observed, updated_at: observed,
    }
    this.creates.set(key, { operation, request, reads: 0 })
    return json(operation, 202)
  }

  private operation(id: string) {
    const completed = this.diskOperations.get(id)
    if (completed) return completed
    const receipt = [...this.creates.values()].find(entry => entry.operation.operation_id === id)
    if (!receipt) throw new PlatformError(404, { code: "FIXTURE_OPERATION_MISSING" })
    if (receipt.operation.state !== "queued" || this.scene === "create-pending" || ++receipt.reads < 2) return receipt.operation
    const machineId = "fixture-created-" + id.replace("fixture-operation-", "")
    if (this.scene === "create-failed" || this.scene === "create-partial") {
      receipt.operation = {
        ...receipt.operation, state: "failed", stage: "complete", revision: 2,
        effect: this.scene === "create-partial" ? "partial" : "none",
        error: { code: "RESOURCE_EXHAUSTED", message: "The fixture worker is out of capacity." },
      }
    } else {
      const machine = fixtureMachine(machineId, receipt.request.start ? "running" : "stopped", receipt.request.name)
      machine.resources = { ...machine.resources!, ...receipt.request.resources }
      machine.spec = { resources: machine.resources }
      this.machineRows.push(machine)
      receipt.operation = { ...receipt.operation, state: "succeeded", stage: "complete", revision: 2, effect: "applied", machine_id: machineId }
    }
    return receipt.operation
  }

  private diskOperation(key: string, kind: string, machineID?: string, result?: Operation["result"]) {
    const op: Operation = { operation_id: key, kind, machine_id: machineID, revision: 1, stage: "complete",
      state: "succeeded", effect: "applied", result: structuredClone(result) }
    this.diskOperations.set(key, op)
    return json(op, 202)
  }

  async response(path: string, init: RequestInit = {}): Promise<Response> {
    init.signal?.throwIfAborted()
    const target = new URL(path, location.origin + "/v1/")
    const key = target.pathname.slice("/v1/".length)
    const method = init.method ?? "GET"
    if (method === "GET" && (key === "agent-accounts" || key.endsWith("/agent-auth"))) {
      return page(["claude-code", "codex", "antigravity"].map(provider =>
        ({ provider, connected: false, auto_sync: true, account_connected: false, synced: false, account_count: 0, accounts: [], assignment_mode: "default", available_accounts: [] })))
    }
    if (key === "integrations/composio/project") {
      if (method === "PUT") {
        const input = JSON.parse(String(init.body))
        this.project.configured ||= Boolean(input.api_key)
        this.project.api_key_configured = this.project.configured
        this.project.webhook_secret_configured ||= Boolean(input.webhook_secret)
        this.project.base_url = input.base_url ?? this.project.base_url
      }
      return json(this.project)
    }
    if (key === "integrations/composio/connections" && method === "GET") return page([])
    if (key === "events") return delay(init.signal)
    if (key === "auth/logout") return new Response(null, { status: 204 })
    if (method === "POST" && key === "machines") return this.create(init)
    const [collection, id, resource, subresource] = key.split("/")
    if (method === "POST" && (key === "volumes" || collection === "machines" && (resource === "volume-attachments" || resource === "start"))) {
      const opID = "fixture-disk-" + new Headers(init.headers).get("Idempotency-Key")
      if (this.diskOperations.has(opID)) return json(this.diskOperations.get(opID), 202)
      const input = JSON.parse(String(init.body))
      if (key === "volumes") {
        const volume: Volume = { ...input, volume_id: "fixture-volume-" + this.fixtureVolumes.size, owner_id: "fixture-owner",
          runtime_bundle_id: profile.runtime_bundle_id, revision: 1, state: "available", snapshots: [], attachments: [] }
        this.fixtureVolumes.set(volume.volume_id, volume)
        return this.diskOperation(opID, "volume", undefined, { volume })
      }
      const machine = this.machineRows.find(item => item.machine_id === id)
      if (machine?.power_state !== "stopped" || machine.binding_generation !== input.expected_generation) {
        throw new PlatformError(409, { code: "STATE_CONFLICT" })
      }
      if (resource === "volume-attachments") {
        const volume = this.fixtureVolumes.get(input.volume_id)
        if (!volume || volume.revision !== input.expected_volume_revision) throw new PlatformError(409, { code: "REVISION_CONFLICT" })
        volume.attachments.push({ attachment_id: opID, machine_id: id, volume_id: volume.volume_id, instance_id: id,
          device_key: input.device_key, mode: input.mode, state: "reserved", capture_policy: "include", fork_policy: "clone", revision: 1 })
        volume.revision++
        machine.revision++
        return this.diskOperation(opID, "volume", id, { volume })
      }
      Object.assign(machine, fixtureMachine(id, "running", machine.name), {
        revision: machine.revision + 1, resources: machine.resources, spec: machine.spec,
      })
      for (const volume of this.fixtureVolumes.values()) {
        for (const lease of volume.attachments) if (lease.machine_id === id) lease.state = "attached"
      }
      return this.diskOperation(opID, "start", id)
    }
    if (key === "automations") {
      const targetId = target.searchParams.get("machine_id")
      if (method === "GET") return page(this.jobs.filter(job => !targetId || job.machine_id === targetId))
      if (method === "POST") {
        const input = JSON.parse(String(init.body))
        const job = { ...input, id: "job_" + crypto.randomUUID(), entry_path: input.script_path || guestWorkspace + "/" + input.name + ".run.ts", state: "ready", generation: 0 }
        this.jobs.push(job)
        return json(job, 201)
      }
    }
    if (collection === "automations" && id) {
      const job = this.jobs.find(job => job.id === id)
      if (!job) throw new PlatformError(404, { code: "NOT_FOUND" })
      if (!resource && method === "GET") return json(job)
      if (!resource && method === "PATCH") {
        job.enabled = JSON.parse(String(init.body)).enabled
        job.state = job.enabled ? "ready" : "exited"
        return json(job)
      }
      if (!resource && method === "DELETE") {
        this.jobs = this.jobs.filter(candidate => candidate.id !== id)
        return json({ ...job, enabled: false, state: "exited" })
      }
      if (resource === "description" && method === "GET") return json({ state: "missing", source_hash: "" })
    }
    if (key === "automation-descriptions") return json({ items: {} })
    if (collection === "execs" && method === "DELETE") {
      this.shells = this.shells.filter(shell => shell.exec_id !== id)
      return new Response(null, { status: 204 })
    }
    if (method === "POST" && collection === "machines" && id && resource === "execs" && !subresource) {
      const machine = this.machineRows.find(machine => machine.machine_id === decodeURIComponent(id))
      if (!machine) throw new PlatformError(404, { code: "MACHINE_NOT_FOUND", message: "The fixture machine is unavailable." })
      const exec_id = this.shells.length ? "fixture-exec-" + crypto.randomUUID() : "fixture-exec"
      const session = { exec_id, machine_id: machine.machine_id, state: "running", tty: true }
      this.shells.push(session)
      return json(session, 201)
    }
    if (method !== "GET") throw new PlatformError(501, { code: "FIXTURE_ACTION_UNAVAILABLE", message: "This action requires a connected platform." })
    if (key === "control") return json(control)
    if (key === "machines") {
      if (this.scene === "loading") return delay(init.signal)
      if (this.scene === "error") throw new PlatformError(503, { code: "RUNTIME_UNAVAILABLE", message: "The worker is unavailable." })
      return page(this.machineRows)
    }
    if (key === "templates") return page([fixtureTemplate])
    if (key === "runtime-profiles") return page([profile])
    if (key === "networks") return page([network])
    if (key === "system/settings") return json({ revision: 1, default_idle_seconds: 1800, default_boot_mode: "system", default_network_mode: "native",
      default_lifecycle_revision: 1, default_lifecycle_policy: {
        auto_standby: true, standby_after_seconds: 300, auto_hibernate: true, hibernate_after_seconds: 1800,
        keep_running: false, reclaim_priority: 50, pressure_reclaim: "idle_only", min_running_after_wake_seconds: 60,
        retry_backoff_seconds: 30, wake_conditions: { api_access: true, service_access: true },
      } })
    if (key === "system/diagnostics") return json({ runtime_ready: true })
    if (key === "system/metrics") return json({
      availability: "unavailable", source: "worker", scope: "worker", platform,
    } satisfies SystemMetrics)
    if (key === "operations") return page([...Array.from(this.creates.values(), entry => entry.operation), ...this.diskOperations.values()])
    if (collection === "operations" && id) {
      const op = this.operation(decodeURIComponent(id))
      if (resource === "wait" && this.scene === "create-pending" && op.state === "queued" &&
          (target.searchParams.get("until") === "terminal" || target.searchParams.has("after_revision"))) return delay(init.signal)
      return json(op)
    }
    if (key === "volumes") return page([...this.fixtureVolumes.values()])
    if (collection === "volumes" && this.fixtureVolumes.has(id) && !resource) return json(this.fixtureVolumes.get(id))
    if (emptyPaths.has(key)) return page([])
    if (collection === "machines" && id) {
      const machine = this.machineRows.find(machine => machine.machine_id === decodeURIComponent(id))
      if (!machine) throw new PlatformError(404, { code: "MACHINE_NOT_FOUND", message: "The fixture machine is unavailable." })
      if (!resource) return json(machine)
      if (resource === "volume-attachments") return page([...this.fixtureVolumes.values()].flatMap(volume => volume.attachments.filter(lease => lease.machine_id === id)))
      if (resource === "networks") return json({ networks: [], status: "applied" })
      if (resource === "services") return page(this.fixtureServices(machine))
      if (resource === "network" && machine.network) return json(atlasNetwork)
      if (resource === "execs") return page(this.shells.filter(shell => shell.machine_id === machine.machine_id))
      if (emptyMachinePaths.has(resource)) return page([])
      if (resource === "resources") return json({
        machine_id: machine.machine_id, binding_generation: machine.binding_generation,
        power_state: machine.power_state, requested: machine.resources, issues: {},
      })
      if (resource === "metrics") {
        const availability = this.scene === "metrics-stale" ? "stale" : this.scene === "metrics-partial" ? "partial"
          : this.scene === "metrics-unavailable" || machine.power_state !== "running" ? "unavailable" : "available"
        const sampled = availability !== "unavailable"
        const value = this.scene === "metrics-zero" ? 0 : 240
        return json({
          availability, source: "worker", scope: "machine", platform,
          ...(sampled ? {
            observed_at: observed, cpu_millis: value, memory_mb: availability === "partial" ? null : 746, disk_used_mb: 1880,
            execution: {
              binding_id: machine.machine_id + "-binding", binding_generation: machine.binding_generation,
              incarnation_id: machine.machine_id + "-execution", execution_epoch: availability === "stale" ? 0 : 1,
            },
          } : { issues: { runtime: { code: "METRICS_UNAVAILABLE", message: "No sample for this execution." } } }),
        } satisfies MachineMetrics)
      }
      if (resource === "files" && subresource === "list") {
        if (this.scene === "files-denied") throw new PlatformError(403, { code: "PERMISSION_DENIED", message: "Access to this folder was denied." })
        if (this.scene === "files-stale") throw new PlatformError(409, { code: "GENERATION_CONFLICT", message: "The machine execution changed." })
        if (machine.power_state !== "running" || this.scene === "files-unavailable") {
          throw new PlatformError(409, { code: "GUEST_FILE_TRANSFER_UNSUPPORTED", message: "File access is unavailable for this execution." })
        }
        if (this.scene === "files-empty") return page([])
        if (this.scene === "38" && (target.searchParams.get("path") ?? "/") === "/") return page(fixtureRoot)
        if (this.scene === "files-paginated") return target.searchParams.get("cursor") ? page(fixtureFiles.slice(2)) : page([
          ...fixtureFiles.slice(0, 2),
          { name: "a-long-filename-for-testing-ellipsis-and-full-keyboard-access.md", type: "file", size: 512 },
        ], "fixture-page-two")
        return page(fixtureFiles)
      }
      if (resource === "files") {
        if (this.scene === "files-too-large") throw new PlatformError(413, { code: "FILE_TOO_LARGE", message: "The file exceeds the preview limit." })
        if (target.searchParams.get("path")?.endsWith("sample.bin")) return new Response(Uint8Array.of(0, 255, 10, 65))
        return new Response("# Atlas workspace\nDevelopment files\n")
      }
    }
    throw new PlatformError(404, { code: "FIXTURE_ROUTE_UNAVAILABLE", message: "No fixture is defined for this request." })
  }
}
