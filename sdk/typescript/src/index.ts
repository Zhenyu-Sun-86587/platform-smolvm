import { combineSignals, FetchTransport } from "./transport.js"
import type { ClientOptions } from "./transport.js"
import { OperationError, PlatformError, UnknownWriteError, responseError } from "./errors.js"
import { checkedInteger, followEvents, observeUntil, query as withQuery } from "./streaming.js"
import type { FollowEventsOptions, WaitOptions } from "./streaming.js"
import { ExecsResource, FilesResource, MachinesResource, OperationsResource, TasksResource } from "./resources.js"
import type { ExecSession, ExecSpec, PageOptions, PowerAction } from "./resources.js"
import { FileSystemResource } from "./files.js"
import { ComputerResource } from "./computer.js"
import { SnapshotVersionsResource } from "./snapshot-versions.js"
import type { SnapshotRestoreOptions } from "./snapshot-versions.js"
import { MachineSpecBuilder } from "./machine-spec.js"
import type { SpecDeleteAfter } from "./machine-spec.js"
import { MachineBackupsResource, MachineStorageResource } from "./machine-storage.js"
import { AgentSessionsResource } from "./agent-sessions.js"
import { ComposioResource } from "./composio.js"
import { AccountResource } from "./personal-account.js"
import { AutomationsResource } from "./automations.js"
import { CredentialAccountsResource } from "./credential-accounts.js"
import { DevicesResource, GuestGrantsResource } from "./devices.js"
import { EnvironmentEntriesResource, EnvironmentResource } from "./environment.js"
import { DomainsResource, MachineIngressResource, PortsResource } from "./machine-ingress.js"
import { ApiKeysResource, DisksResource, RegionsResource } from "./management-resources.js"
import { MigrationsResource } from "./migrations.js"
import { NetworksResource, ProxiesResource, ServicesResource } from "./networks.js"

export { FilesystemError, MachineFileExistsError, MachineFileNotFoundError, MachineIsADirectoryError,
  MachineNotADirectoryError, MachinePermissionError, OperationError, PlatformError, UnknownWriteError,
  WaitTimeoutError } from "./errors.js"
export * from "./resources.js"
export * from "./snapshot-versions.js"
export * from "./machine-storage.js"
export * from "./files.js"
export * from "./agent-sessions.js"
export * from "./composio.js"
export * from "./computer.js"
export * from "./computer-models.js"
export * from "./machine-spec.js"
export * from "./personal-account.js"
export * from "./automations.js"
export * from "./credential-accounts.js"
export * from "./devices.js"
export * from "./environment.js"
export * from "./machine-ingress.js"
export { suggestMachineName } from "./machine-name.js"
export * from "./management-resources.js"
export * from "./migrations.js"
export * from "./networks.js"
export { GuestSelfDeleteUnknownError } from "./guest-self-delete.js"
export type { GuestSelfDeleteIntent } from "./guest-self-delete.js"
export type { ClientOptions, Fetcher } from "./transport.js"
export type { FollowEventsOptions, WaitOptions } from "./streaming.js"

export type Effect = "none" | "applied" | "partial" | "unknown"
export type OperationState = "queued" | "dispatching" | "observing" | "succeeded" | "failed" | "cancelled" | "recovery_required"
export type PowerState = "running" | "standby" | "hibernated" | "stopped" | "unknown"
export type SourceDisposition = "RUNNING" | "STANDBY" | "HELD" | "EXITED" | "UNKNOWN"
export type CaptureMode = "vm" | "managed_tasks"
export type VolumeRestorePolicy = "exact" | "clone_conflicts"
export type BackupScope = "platform_snapshots" | "durable_runtime"
export interface BackupPolicy { policy_id: string; scope: BackupScope; interval_seconds: number; retain: number }
export interface BackupRun {
  backup_id: string; policy_id: string; scope: BackupScope; control_epoch: string
  state: "running" | "verified" | "failed" | "retiring" | "retired"
  started_at: string; finished_at?: string; failure_code?: string
}
export type WorkerPlacement = { mode: "auto" } | { mode: "pinned"; worker_id: string }
export type WorkerMode = "active" | "cordoned" | "draining" | "drained" | "decommissioned"
export interface WorkerMaintenance {
  worker_id: string
  mode: WorkerMode
  revision: number
  phase: string
  coverage: string
  reason?: string
  blockers?: string[]
}
export interface WorkerResources {
  vcpus: number
  memory_mib: number
  storage_bytes: number
  heavy_slots: number
}
export interface WorkerBudgetPressure {
  level: string
  headroom_bytes?: number | null
  memory_psi_some_avg10?: number
  memory_psi_full_avg10?: number
  cpu_psi_some_avg10?: number
}
export interface WorkerSamplePressure {
  available_memory_mib: number
  disk_free_bytes: number
  memory_stalled: boolean
  disk_stalled: boolean
}
export interface WorkerSample {
  sequence?: number
  source: string
  session?: { host_boot_id: string; broker_session_id: string; node_session_id: string }
  budget: {
    capacity: WorkerResources
    allocated?: WorkerResources
    physical?: WorkerResources
    storage_available_bytes?: number
    storage_min_free_bytes?: number
    pressure?: WorkerBudgetPressure
    memory_oversubscribed?: boolean
  }
  pressure?: WorkerSamplePressure
  profiles?: { runtime_instance_id: string; local_instance_id: string; ready: boolean }[]
}
export interface WarmPoolStatus {
  template_id: string
  template_name?: string
  runtime_instance_id: string
  worker_id?: string
  cpu_count: number
  memory_mib: number
  memory_fork_profile?: string
  status: "ready" | "warming" | "draining" | "idle" | "unavailable" | string
  ready_slots: number
  warming_slots: number
  draining_slots: number
  preparation_ms?: number
}
export interface Worker {
  worker_id: string
  name: string
  enrollment_generation?: number
  enrollment_status?: "active" | "revoked"
  desired_mode: WorkerMode
  observed_status: string
  revision: number
  fresh_budget: boolean
  sample?: WorkerSample
  sampled_at?: string
  maintenance: WorkerMaintenance
}
export interface PlacementReservation {
  operation_id: string
  worker_id: string
  runtime_instance_id: string
  bundle_id: string
  phase: string
  attempt: number
  request_digest: string
  native_digest?: string
  control_epoch: string
  resources: WorkerResources
  native_attempt: number
  updated_at: string
}
export interface RuntimeProfile {
  worker_id?: string
  local_instance_id?: string
  runtime_instance_id: string
  runtime_bundle_id: string
  state_reader_id: string
  status: string
  verification_status: string
  security_status: string
  boot_profiles: string[]
  running_bindings: number
  standby_bindings: number
  hibernated_bindings: number
  bundle_binding_refs: number
  bundle_snapshot_refs: number
  capabilities: Record<string, Capability>
}
export interface ActivityPolicy { allow_active_tasks?: boolean }
export type DesktopProfile = "software-vnc-v1" | "computer-use-v1"
export interface DesktopSession {
  desktop_session_id: string
  machine_id: string
  service_id: string
  lease_id: string
  binding_id: string
  binding_generation: number
  execution_epoch: number
  state: "active" | "released" | "suspect"
  revision: number
  expires_at: string
  desktop_profile?: DesktopProfile
  end_reason?: string
}
export type MemoryForkBackend = "native" | "kernel_cow" | "auto"
export type MemoryForkProfile = "native" | "kernel_cow_anon_v1"
export interface MemoryForkObservation {
  profile: string
  kernel_cow_supported: boolean
  native_supported: boolean
  unavailable_reason?: string
}
export interface ForkBatch {
  visibility?: MachineVisibility
  managed_agent_sessions?: boolean
  managed_automations?: boolean
  memory_fork_backend?: MemoryForkBackend
  isolated?: boolean
  children: { name: string }[]
  require_independent?: boolean
  admission?: "all_or_reject" | "best_effort"
  volume_policy?: { default?: "clone" }
}
export interface ErrorDetail {
  candidates?: { worker_id: string; runtime_instance_id?: string; reason: string }[]
  code?: string
  file_code?: string
  message?: string
  effect?: Effect
  retry?: string
  operation_id?: string
  snapshot_id?: string
  request_id?: string
  exec_id?: string
  run_id?: string
  capability?: string
  reason_code?: string
  stage?: string
  scope?: string
  [key: string]: unknown
}
export interface OperationChild {
  ordinal: number
  machine_id: string
  binding_id: string
  state: string
  attempt: number
  resource_independence?: "unknown" | "verified" | "failed"
  error_code?: string
}
export interface OperationResult extends Record<string, unknown> {
  boot_environment_revision?: import("./environment.js").EnvironmentRevision
  disk_writers?: import("./machine-storage.js").DiskBackupWriter[]
  managed_automations?: boolean
  captured_automations?: number
  paused_automations?: number
  automation_restore_command?: string
  requested_memory_fork_backend?: MemoryForkBackend
  selected_memory_fork_backend?: Exclude<MemoryForkBackend, "auto">
  memory_fork_profile?: string
}
export interface Operation {
  worker_id?: string
  operation_id: string
  control_epoch?: string
  source_machine_id?: string
  binding_id?: string
  runtime_name?: string
  created_at?: string
  updated_at?: string
  revision: number
  state: OperationState
  machine_id?: string
  machine_name?: string
  kind: string
  stage: string
  effect: Effect
  source_disposition?: SourceDisposition
  source_lock_released?: boolean
  children?: OperationChild[]
  binding_generation?: number
  error?: ErrorDetail | null
  result?: OperationResult | null
}
export interface Capability { memory_fork?: MemoryForkObservation; status?: "supported" | "unsupported" | "unknown"; contract_version?: number; constraints?: Record<string, unknown>; supported: boolean; reason_code?: string | null; message?: string; verified_profile?: string }
export type GuestFileCapability = "files.list" | "files.read" | "files.write" | "files.preview" | "files.edit"
export interface GuestFileConstraints {
  max_bytes?: number
  transport?: "native_agent" | "official_runtime"
}
export interface GuestFileEntry { name: string; type: string; size: number }
export interface GuestFileUpload { upload_id: string; state: "uploaded"; path: string; size: number; sha256: string }
export interface MetricExecution {
  binding_id: string
  binding_generation: number
  incarnation_id: string
  execution_epoch: number
}
export interface MetricObservation {
  availability?: "available" | "partial" | "unavailable" | "stale"
  source?: string
  scope?: "machine" | "worker" | "official_runtime"
  observed_at?: string
  execution?: MetricExecution
  issues?: Record<string, { code: string; message: string }>
}
export interface PlatformMetrics { active_access_holds: number; wake_waiters: number; operations_by_state: Record<string, number> }
export interface PressureSample { someAvg10: number; someAvg60: number; fullAvg10: number; fullAvg60: number }
export interface MachineMetrics extends MetricObservation {
  name?: string; at?: string; state?: string; vcpus?: number; memory_limit_mb?: number
  cpu_millis?: number | null; cpu_limit_millicpus?: number | null; memory_mb?: number | null; rss_mb?: number | null
  disk_used_mb?: number | null; disk_gb?: number | null; egress_bytes?: number | null
  pressure?: Record<"cpu" | "memory" | "io", PressureSample> | null
  platform: PlatformMetrics
}
export interface SystemMetrics extends MetricObservation {
  allocated_cpus?: number; allocated_memory_mb?: number; used_cpus?: number; used_memory_mb?: number
  host_memory_total_mb?: number | null; host_memory_available_mb?: number | null
  used_disk_gb?: number; boot_id?: string; platform: PlatformMetrics
}
export interface Control {
  principal?: { principal_id?: string; username?: string; organization_id?: string; organization_role?: OrganizationRole;
    installation_owner?: boolean; organization_key?: boolean; scope?: { access: string; machine_id?: string } }
  installation_id?: string
  control_epoch: string
  default_boot_mode?: BootMode
  runtime_ready?: boolean
  runtime_version?: string
  build?: string
  maintenance?: boolean
  csrf_token?: string
  capabilities?: Record<string, Capability>
}
export interface Resources { cpu_count: number; memory_mib: number; storage_gib?: number; overlay_gib?: number }
export type ResourcePatch = Partial<Resources> & { cpu_limit_millicpus?: number | null; balloon_target_mib?: number }
export interface MachineResourceStatus {
  machine_id: string
  binding_generation: number
  power_state: string
  requested: ResourcePatch
  execution?: { instance_id: string; incarnation_id: string; execution_epoch: number }
  compute?: {
    profile: string
    capture_compatible: boolean
    capabilities: Record<string, { supported: boolean; available_now: boolean; reason: string | null }>
    observed: {
      cpus?: { created: number; capacity: number } | null; online_cpus?: number | null
      memory_mib?: number | null
      ram?: { boot_mib: number; mapped: number; plugged: number; capacity: number } | null
      balloon?: { target_mib: number; actual_mib: number } | null; scope_memory_current_bytes?: number | null
    }
    pending?: { operation_id: string; stage: string } | null
  }
  cpu_limit?: { requested_millicpus: number | null; quota_usec: number | null; period_usec: number }
  issues: Record<string, { code: string; message: string }>
}
export interface IdlePolicy { enabled: boolean; timeout_seconds: number }
export interface WakeConditions { api_access: boolean; service_access: boolean; private_network_packet: boolean; allow_cold_start: boolean }
export interface LifecyclePolicy {
  schema_version: number; auto_standby: boolean; standby_after_seconds: number
  auto_hibernate: boolean; hibernate_after_seconds: number; keep_running: boolean
  reclaim_priority: number; pressure_reclaim: "disabled" | "idle_only"; wake_conditions: WakeConditions
  activity: { protect_running_tasks: boolean; protect_exec_sessions: boolean; protect_inbound_connections: boolean;
    protect_outbound_connections: boolean; protect_running_leases: true; unknown: "block_auto_sleep" }
  min_running_after_wake_seconds: number; retry_backoff_seconds: number
}
export type LifecyclePolicyPatch = Partial<Omit<LifecyclePolicy, "wake_conditions" | "activity">> & {
  wake_conditions?: Partial<WakeConditions>; activity?: Partial<LifecyclePolicy["activity"]>
}
export interface LifecycleWorkerStatus {
  power: string
  blockers: string[]
  controlled_suspended: boolean
  idle_ms?: number | null
  next_action?: { kind: string; origin: string; eligible_after_ms: number } | null
  collectors: Record<string, { fresh?: boolean; session: string; seq: number }>
  last_decision?: {
    operation_id: string; kind: string; origin: string; stage: string; error?: string | null
    start_worker_memory_bytes?: number | null; end_worker_memory_bytes?: number | null
    created_at_ms?: number; finished_at_ms?: number | null
  } | null
  pressure?: { admission_throttled: boolean; sample?: Record<string, unknown> | null; last_balloon?: Record<string, unknown> | null } | null
  instance_id?: string; incarnation_id?: string | null; execution_epoch?: number
  statepoint?: string | null; collector_generation?: string; activity_seq?: number
  binding_revision?: number; applied_revision?: number; effective_policy?: LifecyclePolicy; first_launch_supported?: boolean
}
export interface LifecycleStatus {
  supported: boolean
  operation_id?: string
  effective_status?: "pending" | "applied" | "disabled" | "blocked"
  effective_blockers?: string[]
  desired_revision: number; applied_revision: number; default_revision: number; source: string
  desired: LifecyclePolicy; applied?: LifecyclePolicy; last_error?: string; overrides?: LifecyclePolicyPatch
  worker?: LifecycleWorkerStatus
}
export interface PolicyApplication {
  application_id: string; default_policy_revision: number; complete: boolean; policy: LifecyclePolicy
  machines: { machine_id: string; expected_revision: number; state: "applied" | "pending" | "rejected"; reason?: string }[]
}
export interface RunningLease {
  lease_id: string; machine_id: string; semantics_version: number; execution_epoch?: number
  binding_generation?: number; principal_id?: string
  revision: number; state: string; reason: string; expires_at: string; release_reason?: string; lease_token?: string
}
export type BootMode = "oci" | "system"
export type NetworkMode = "native" | "fixed_internal"
export interface NetworkSelection { network_id?: string; mode?: NetworkMode }
export interface PrivateNetwork { network_id: string; runtime_instance_id: string; cidr: string }
export interface MachineNetwork extends Required<NetworkSelection> {
  state: "published" | "reserved" | "unavailable"
  attachment_id?: string
  private_ipv4?: string
  guest_ipv4?: string
  dns_name?: string
  machine_dns_name?: string
}
export interface NetworkDefaults { default_network_mode?: NetworkMode; default_network_id?: string }
export interface CreateVolumeAttachment { volume_id: string; mount_path: string; mode?: "rw" | "ro" }
export type OrganizationRole = "owner" | "admin" | "member"
export type MachineVisibility = "private" | "shared"
export interface Organization {
  organization_id: string
  name: string
  role: OrganizationRole
  created_at: string
}

export interface CreateMachine {
  owner_principal_id?: string
  visibility?: MachineVisibility
  memory_fork_profile?: MemoryForkProfile
  placement?: WorkerPlacement
  live_compute_growth?: boolean
  cold_start?: boolean
  lifecycle_policy?: LifecyclePolicyPatch
  boot_mode?: BootMode
  runtime_instance_id?: string
  network?: NetworkSelection
  volume_attachments?: CreateVolumeAttachment[]
  isolated?: boolean
  name: string
  template_id: string
  resources?: Partial<Resources>
  idle_policy?: IdlePolicy
  start?: boolean
}
export interface CreateMachineFromSnapshot {
  name: string
  from_snapshot?: string
  team_id?: string
  isolated?: boolean
}
export interface Machine extends Omit<CreateMachine, "lifecycle_policy" | "network"> {
  organization_id?: string
  web_url?: string
  desktop_url?: string
  delete_at?: string
  labels?: Record<string, string>
  lifecycle_policy?: LifecycleStatus
  resources?: Resources & ResourcePatch
  network?: Required<NetworkSelection>
  machine_id: string
  worker_id?: string
  desktop_profile?: DesktopProfile
  guest_hostname?: string
  guest_hostname_status?: "pending" | "applied" | "on_start" | "on_wake"
  spec?: { resources?: Resources }
  revision: number
  binding_generation: number
  ready: boolean
  readiness_revision?: number
  owner_status?: string
  last_confirmed_power_state?: PowerState
  power_state?: PowerState
  health?: {vm: string; guest_management: string; workload: string; workload_error?: {code: string; message: string}; network_identity: string; services: string}
  observed_state: string
  availability: string
  desired_power: string
  operation_id?: string | null
  observed_at?: string | null
  last_user_activity_at?: string | null
  blocked_reasons?: string[]
  capabilities?: Record<string, Capability>
  runtime_identity?: Record<string, unknown> | null
  runtime_name?: string
  guest_management_status?: string
  task_metadata_status?: "complete" | "unavailable" | "stale"
  state_reason?: unknown
  binding?: {
    binding_id?: string
    worker_id?: string
    runtime_instance_id?: string
    runtime_bundle_id?: string
    execution_epoch?: number
    incarnation_id?: string
    runtime_identity?: Record<string, unknown> | null
    state_reason?: unknown
    guest_management_evidence?: { ssh_ready?: boolean; ssh_host_key?: string }
  }
  keep_running?: boolean
}
export interface TaskSpec {
  argv: string[]
  cwd?: string
  user?: string
  env?: Record<string, string>
  task_key?: string
  output_limit?: number
  output_policy?: string
}
export interface Task {
  task_id?: string
  id?: string
  machine_id: string
  state: "accepted" | "starting" | "running" | "cancelling" | "succeeded" | "failed" | "cancelled" | "unknown" | "interrupted"
  observed_at?: string
  exit_code?: number | null
  origin_machine_id?: string
  origin_task_id?: string
  binding_generation?: number
  reason?: string
  signal?: string
  revision?: number
  operation_id?: string
  environment_revision?: import("./environment.js").EnvironmentRevision
}
export interface ServiceSpec {
  name: string
  protocol: "http" | "https" | "ssh" | "tcp-mtls" | "vnc"
  guest_port: number
  readiness?: unknown
  auth?: unknown
}
export interface ServiceObservation {
  status: "unknown" | "ready" | "unavailable" | "stale"
  stage: "configuration" | "wake" | "guest_management" | "worker_upstream" | "public_dns" | "public_tls"
  scope: "configuration" | "worker_upstream" | "public_ingress"
  service_revision: number
  binding_generation?: number
  execution_epoch?: number
  observed_at?: string
  reason_code?: string
  operation_id?: string
}
export interface Service extends ServiceSpec {
  observation?: ServiceObservation
  service_id: string
  machine_id: string
  revision: number
  public_host?: string
  public_port?: number
  enabled?: boolean
  [key: string]: unknown
}
export interface CaptureConfiguration {
  status: "verified" | "unknown"
  schema_version?: number
  source_machine_revision?: number
  capture_id?: string
  manifest_digest?: string
  template_id?: string
  source?: string
  spec_digest?: string
  spec?: {
    template_id?: string; boot_mode?: BootMode; resources?: ResourcePatch; live_compute_growth?: boolean; memory_fork_profile?: MemoryForkProfile
    network?: NetworkSelection & { route_domain_id?: string; cidr?: string }
  }
  reason_code?: string
}
export interface CaptureSummary {
  capture_mode: CaptureMode
  configuration: CaptureConfiguration
  ram: "included" | "excluded" | "unknown"
  ram_bytes?: number
  disks?: { role: string; device_id?: string; volume_id?: string; generation_id?: string; read_only?: boolean; capacity_bytes?: number }[]
  verified_at?: string
  restore_policies?: VolumeRestorePolicy[]
  reason_code?: string
}
export interface Snapshot {
  capture_summary?: CaptureSummary
  snapshot_id: string
  capture_mode?: CaptureMode
  managed_automations?: true
  captured_automations?: number
  vm_provenance?: {
    operation_id: string
    runtime_instance_id: string
    runtime_bundle_id: string
    state_reader_id: string
    runtime_capture_id: string
  }
  source_machine_id?: string
  revision?: number
  purpose: "clone" | "recovery"
  task_content: string
  state: string
  label?: string
  sha256?: string
  size_bytes?: number
  created_at?: string
  [key: string]: unknown
}
export type MachineTokenAction = "exec" | "files"
export type TokenScope = { access: "read" | "manage" | "tunnel"; machine_id?: string }
  | { access: "machine"; machine_ids: string[]; actions: MachineTokenAction[] }
export interface TokenSpec {
  label: string
  scope: TokenScope
  expires_at?: string
}
export interface VolumeSpec {
  name: string
  capacity_bytes: number
  runtime_instance_id: string
  lifecycle?: "persistent" | "ephemeral" | "machine"
}
export interface Volume extends VolumeSpec {
  worker_id?: string
  volume_id: string
  owner_id: string
  runtime_bundle_id: string
  lifecycle: "persistent" | "ephemeral" | "machine"
  machine_instance_id?: string
  revision: number
  state: "available" | "changing" | "deleted"
  head_resource_id?: string
  generation_id?: string
  snapshots: VolumeSnapshot[]
  attachments: VolumeAttachment[]
}
export interface VolumeSnapshot {
  snapshot_id: string
  generation_id: string
  source_revision: number
  capacity_bytes: number
  volume_id?: string
  volume_revision?: number
}
export interface VolumeAttachmentSpec {
  volume_id: string
  device_key?: string
  mount_path?: string
  mode?: "rw" | "ro"
  snapshot_id?: string
  fork_policy?: "clone" | "share_immutable" | "reject"
  capture_policy?: "include" | "external"
  expected_volume_revision?: number
}
export interface VolumeAttachment {
  device_key: string
  mount_path?: string
  attachment_id: string
  instance_id: string
  mode: "rw" | "ro"
  fork_policy: "clone" | "share_immutable" | "reject"
  capture_policy: "include" | "external"
  state: "reserved" | "attached" | "unknown"
  revision: number
  generation_id?: string
  volume_id?: string
  machine_id?: string
  binding_id?: string
}
export interface Token extends TokenSpec {
  token_id: string
  revision: number
  created_at: string
  revoked_at?: string
  token?: string
}
export interface Mutation { epoch: string; key: string }
export interface WriteOptions { method?: string; revision?: number; intent?: Mutation; signal?: AbortSignal }
export interface MachineWriteOptions extends WriteOptions { generation?: number }
export interface PrivatePacketWakeRule {
  rule_id: string
  source_attachment_id: string
  target_attachment_id: string
  transport: "tcp" | "udp"
  guest_port: number
  enabled: boolean
  revision: number
  source_current: boolean
  source_incarnation_id?: string | null
  source_execution_epoch?: number | null
  last_wake?: {
    operation_id: string
    rule_revision: number
    execution_epoch: number
    authorized: boolean
    datagram?: "forwarded" | "dropped" | "unknown" | null
  } | null
}
export interface Page<T> { items: T[]; next_cursor?: string }
export interface TaskChunk { start: number; next: number; gap: boolean; bytes: Uint8Array }
export interface PlatformEvent { id: string; type: string; data: {
  id: string; control_epoch: string; seq: number; type: string; created_at: string; payload: unknown
  machine_id?: string; operation_id?: string; event_name?: string; resource_kind?: string; resource_id?: string; schema_version?: number
} }
export interface StreamTicket { ticket: string; protocol?: string }
export const terminalStates = new Set<OperationState>(["succeeded", "failed", "cancelled", "recovery_required"])

const segment = encodeURIComponent
export function machine(id: string) { return "machines/" + segment(id) }
function packetWakeRule(id: string, source: string, transport: "tcp" | "udp", port: number) {
  return machine(id) + "/network/wake-rules/" + segment(source) + "/" + transport + "/" + port
}
export function task(id: string) { return "tasks/" + segment(id) }
export function snapshot(id: string) { return "snapshots/" + segment(id) }
export function volume(id: string) { return "volumes/" + segment(id) }
export function volumeSnapshot(id: string) { return "volume-snapshots/" + segment(id) }
export function service(id: string) { return "services/" + segment(id) }
export function operation(id: string) { return "operations/" + segment(id) }

export class Client {
  protected readonly base: URL
  private readonly transport: FetchTransport
  private csrf?: string
  readonly machines = new MachinesResource(this)
  readonly composio = new ComposioResource(this)
  readonly computer = new ComputerResource(this)
  readonly account = new AccountResource(this)
  readonly automations = new AutomationsResource(this)
  readonly credentialAccounts = new CredentialAccountsResource(this)
  readonly devices = new DevicesResource(this)
  readonly guestGrants = new GuestGrantsResource(this)
  readonly machineTokens = this.guestGrants
  readonly apiKeys = new ApiKeysResource(this)
  readonly environment = new EnvironmentResource(this)
  readonly env = new EnvironmentEntriesResource(this, "env")
  readonly secrets = new EnvironmentEntriesResource(this, "secret")
  readonly regions = new RegionsResource(this)
  readonly ingress = new MachineIngressResource(this)
  readonly ports = new PortsResource(this)
  readonly domains = new DomainsResource(this)
  readonly networks = new NetworksResource(this)
  readonly services = new ServicesResource(this)
  readonly proxies = new ProxiesResource(this)
  readonly migrations = new MigrationsResource(this)
  readonly disks = new DisksResource(this)
  readonly volumes = this.disks
  readonly integrations = this.composio
  readonly operations = new OperationsResource(this)
  readonly tasks = new TasksResource(this)
  readonly execs = new ExecsResource(this)
  readonly files = new FilesResource(this)
  readonly fs = new FileSystemResource(this)
  readonly snapshots = new SnapshotVersionsResource(this)
  readonly machineBackups = new MachineBackupsResource(this)
  readonly machineStorage = new MachineStorageResource(this)
  readonly agents = new AgentSessionsResource(this)

  constructor(url: string, protected readonly token?: string, private readonly clientOptions: ClientOptions = {}) {
    this.base = new URL(url.replace(/\/$/, "") + "/v1/")
    this.transport = new FetchTransport(clientOptions)
  }

  close() { this.transport.close() }

  /** Scope calls from the returned client without changing any device's selection. */
  withOrganization(organization: string): Client {
    return this.copySession(new Client(this.base.origin, this.token, { ...this.clientOptions, organization }))
  }

  protected copySession<T extends Client>(client: T): T {
    client.csrf = this.csrf
    return client
  }

  listOrganizations(signal?: AbortSignal) { return this.pages<Organization>("organizations", 100, signal) }

  selectOrganization(organization: string, signal?: AbortSignal) {
    return this.json<{ organization_id: string }>("organizations/current", {
      method: "PUT", signal, headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ organization_id: organization }),
    })
  }

  acceptOrganizationInvitation(token: string, password: string) {
    return this.json<{ organization_id: string; username: string }>("auth/organization-invitations/accept", {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ token, password }),
    })
  }

  setMachineVisibility(id: string, visibility: MachineVisibility, options?: WriteOptions) {
    return this.mutate<{ visibility: MachineVisibility }>(machine(id) + "/visibility", { visibility }, { ...options, method: "PATCH" })
  }

  private url(path: string): URL {
    const pathname = path.split("?")[0]
    if (!pathname || pathname.startsWith("/") || /[:\\]/.test(pathname) ||
        pathname.split("/").some(part => [".", ".."].includes(decodeURIComponent(part)))) {
      throw new Error("Expected a relative API path")
    }
    const url = new URL(path, this.base)
    if (url.origin !== this.base.origin || !url.pathname.startsWith(this.base.pathname)) {
      throw new Error("Expected a relative API path")
    }
    return url
  }

  async response(path: string, init: RequestInit = {}): Promise<Response> {
    const headers = new Headers(init.headers)
    if (this.clientOptions.organization && !headers.has("X-Sandbox-Organization")) headers.set("X-Sandbox-Organization", this.clientOptions.organization)
    if (this.token) headers.set("Authorization", `Bearer ${this.token}`)
    if (this.csrf && !["GET", "HEAD"].includes(init.method ?? "GET")) {
      headers.set("X-CSRF-Token", this.csrf)
    }
    const url = this.url(path)
    const response = await this.transport.fetch(url, { ...init, credentials: "same-origin", headers })
    if (!response.ok) {
      const doc = await response.json().catch(() => ({}))
      const detail = doc?.error && typeof doc.error === "object" ? doc.error : {}
      throw responseError(response.status, detail, url, init)
    }
    return response
  }

  private async json<T>(path: string, init?: RequestInit): Promise<T> {
    const response = await this.response(path, init)
    if (response.status === 204) return undefined as T
    return response.json()
  }

  get<T>(path: string, signal?: AbortSignal, headers?: HeadersInit) { return this.json<T>(path, { signal, headers }) }

  async control(signal?: AbortSignal): Promise<Control> {
    const control = await this.get<Control>("control", signal)
    this.csrf = control.csrf_token
    return control
  }

  async login(username: string, password: string) {
    const login = await this.json<{ csrf_token: string }>("auth/login", {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ username, password })
    })
    this.csrf = login.csrf_token
    return login
  }

  async logout() {
    const response = await this.response("auth/logout", { method: "POST" })
    await response.body?.cancel()
    this.csrf = undefined
  }

  async intent(signal?: AbortSignal): Promise<Mutation> {
    const control = await this.control(signal)
    return { epoch: control.control_epoch, key: crypto.randomUUID() }
  }

  private async write<T>(path: string, method: string, body: BodyInit, headers: Headers, options: WriteOptions): Promise<T> {
    this.url(path)
    const intent = options.intent ? { ...options.intent } : await this.intent(options.signal)
    headers.set("If-Control-Epoch", intent.epoch)
    headers.set("Idempotency-Key", intent.key)
    if (options.revision !== undefined) headers.set("If-Match", `"${options.revision}"`)
    options.signal?.throwIfAborted()
    const init: RequestInit & { duplex?: "half" } = { method, headers, body, signal: options.signal }
    if (body instanceof ReadableStream) init.duplex = "half"
    const revision = options.revision
    let response: Response | undefined
    try {
      response = await this.response(path, init)
      if (response.status === 204) return undefined as T
      return await response.json()
    } catch (error) {
      if (!(error instanceof PlatformError) || error.effect === "unknown" || error.code === "OUTCOME_UNKNOWN" ||
          (!error.code && error.status >= 500)) {
        const retry = body instanceof ReadableStream ? undefined : (signal?: AbortSignal) =>
          this.write<T>(path, method, body, new Headers(headers), { intent, revision, signal })
        throw new UnknownWriteError({ ...intent }, method, path, error, revision,
          response?.headers.get("Location"), retry)
      }
      throw error
    }
  }

  async mutate<T = Operation>(path: string, body: unknown = {}, options: WriteOptions = {}): Promise<T> {
    return this.mutateJSON<T>(path, body, options)
  }

  protected mutateJSON<T>(path: string, body: unknown, options: WriteOptions, headers = new Headers()): Promise<T> {
    headers.set("Content-Type", "application/json")
    return this.write(path, options.method ?? "POST", JSON.stringify(body), headers, options)
  }

  async upload<T = Operation>(path: string, data: Blob | ReadableStream<Uint8Array>,
    options: WriteOptions & { sha256?: string } = {}): Promise<T> {
    const headers = new Headers({ "Content-Type": "application/octet-stream" })
    if (options.sha256) headers.set("X-Content-SHA256", options.sha256)
    return this.write(path, options.method ?? "PUT", data, headers, options)
  }

  waitOperation(id: string, options: WaitOptions<Operation> = {}): Promise<Operation> {
    return observeUntil("operation", id, (signal, previous?: Operation) => this.get<Operation>(
      withQuery(operation(id) + "/wait", options.onUpdate
        ? { until: "change", after_revision: previous ? String(previous.revision) : "0" } : { until: "terminal" }), signal),
      op => !options.onUpdate || terminalStates.has(op.state), options, true)
  }

  async waitOperationSuccess(id: string, options?: WaitOptions<Operation>): Promise<Operation> {
    const op = await this.waitOperation(id, options)
    if (op.state !== "succeeded" || op.effect === "partial" || op.effect === "unknown") {
      throw new OperationError(op)
    }
    return op
  }

  wait(id: string, timeoutMs?: number) { return this.waitOperation(id, { timeoutMs }) }

  page<T>(path: string, { cursor = "", limit = 100, signal }: PageOptions = {}): Promise<Page<T>> {
    return this.get<Page<T>>(withQuery(path, { limit: String(checkedInteger(limit, "limit", 1, 500)), cursor }), signal)
  }

  async *pages<T>(path: string, limit = 100, signal?: AbortSignal): AsyncGenerator<T> {
    const seen = new Set<string>()
    let cursor = ""
    do {
      const page = await this.page<T>(path, { limit, cursor, signal })
      yield* page.items
      cursor = page.next_cursor ?? ""
      if (seen.has(cursor)) throw new Error("Server did not advance cursor")
      seen.add(cursor)
    } while (cursor)
  }

  async *taskOutput(id: string, stream = "stdout", offset = 0, signal?: AbortSignal): AsyncGenerator<TaskChunk> {
    for await (const { start, next, gap, bytes } of this.tasks.output(id, { stream, offset, signal })) {
      if (bytes.length || gap || next !== offset) yield { start, next, gap, bytes }
      offset = next
    }
  }

  /** onOpen runs when the response stream opens, even if there are no events to deliver. */
  async *events(lastEventId = "", signal?: AbortSignal, onOpen?: () => void): AsyncGenerator<PlatformEvent> {
    const headers = new Headers({ Accept: "text/event-stream" })
    if (lastEventId) headers.set("Last-Event-ID", lastEventId)
    const response = await this.response("events", { headers, signal })
    if (!response.body) throw new Error("Event stream has no body")
    const reader = response.body.pipeThrough(new TextDecoderStream()).getReader()
    let pending = ""
    let id = lastEventId
    let type = "message"
    let data: string[] = []
    let dataSize = 0
    try {
      onOpen?.()
      for (;;) {
        const { value, done } = await reader.read()
        if (done) return
        pending += value
        let newline = pending.indexOf("\n")
        while (newline >= 0) {
          if (newline > (1 << 20)) throw new Error("Platform event line exceeds 1 MiB")
          const line = pending.slice(0, newline).replace(/\r$/, "")
          pending = pending.slice(newline + 1)
          if (!line) {
            if (data.length) {
              const text = data.join("\n")
              yield { id, type, data: JSON.parse(text) }
            }
            type = "message"
            data = []
            dataSize = 0
          } else {
            const colon = line.indexOf(":")
            const field = colon < 0 ? line : line.slice(0, colon)
            const value = colon < 0 ? "" : line.slice(colon + 1).replace(/^ /, "")
            if (field === "id" && !value.includes("\0")) id = value
            if (field === "event") type = value
            if (field === "data") {
              dataSize += value.length + 1
              if (dataSize > (1 << 20)) throw new Error("Platform event exceeds 1 MiB")
              data.push(value)
            }
          }
          newline = pending.indexOf("\n")
        }
        if (pending.length > (1 << 20)) throw new Error("Platform event line exceeds 1 MiB")
      }
    } finally {
      await reader.cancel().catch(() => {})
      reader.releaseLock()
    }
  }

  followEvents(options?: FollowEventsOptions) { return followEvents(this, options) }

  async browserSocket(path: string, ticketPath: string, protocol: string, signal?: AbortSignal) {
    const ticket = await this.json<StreamTicket>(ticketPath, { method: "POST", signal })
    const lifetime = combineSignals(signal, this.transport.signal)
    lifetime.throwIfAborted()
    const url = this.url(path)
    url.protocol = url.protocol === "https:" ? "wss:" : "ws:"
    const socket = new WebSocket(url, [protocol, "ticket." + ticket.ticket])
    const close = () => socket.close()
    lifetime.addEventListener("abort", close, { once: true })
    socket.addEventListener("close", () => lifetime.removeEventListener("abort", close), { once: true })
    return socket
  }

  socket<T>(path: string, protocol: string, connect: (url: URL, protocol: string, headers: Headers) => T): T {
    if (!this.token) throw new Error("Bearer authentication is required for a header-based socket")
    const url = this.url(path)
    url.protocol = url.protocol === "https:" ? "wss:" : "ws:"
    const headers = new Headers({ Authorization: `Bearer ${this.token}` })
    if (this.clientOptions.organization) headers.set("X-Sandbox-Organization", this.clientOptions.organization)
    return connect(url, protocol, headers)
  }

  createMachine(spec: CreateMachine | CreateMachineFromSnapshot, options?: WriteOptions) { return this.mutate("machines", spec, options) }
  getMachine(id: string, signal?: AbortSignal) { return this.get<Machine>(machine(id), signal) }
  getMachineMetrics(id: string, signal?: AbortSignal) { return this.get<MachineMetrics>(machine(id) + "/metrics", signal) }
  getSystemMetrics(signal?: AbortSignal) { return this.get<SystemMetrics>("system/metrics", signal) }
  listFiles(id: string, path?: string, signal?: AbortSignal) {
    const endpoint = machine(id) + "/files/list"
    return this.pages<GuestFileEntry>(path === undefined ? endpoint : withQuery(endpoint, { path }), 100, signal)
  }
  downloadFile(id: string, path: string, signal?: AbortSignal) {
    return this.response(withQuery(machine(id) + "/files", { path }), { signal })
  }
  uploadFile(id: string, path: string, data: Blob, options: Omit<WriteOptions, "method"> = {}) {
    return this.upload<GuestFileUpload>(withQuery(machine(id) + "/files", { path }), data, options)
  }
  getMachineResources(id: string, signal?: AbortSignal) { return this.get<MachineResourceStatus>(machine(id) + "/resources", signal) }
  async configureResources(id: string, resources: ResourcePatch, options: MachineWriteOptions = {}) {
    let { revision, generation } = options
    if (revision === undefined || generation === undefined) {
      const current = await this.getMachine(id, options.signal)
      revision ??= current.revision
      generation ??= current.binding_generation
    }
    return this.mutate(machine(id), { resources, expected_generation: generation }, { ...options, method: "PATCH", revision })
  }
  listPrivateNetworks(signal?: AbortSignal) { return this.pages<PrivateNetwork>("networks", 100, signal) }
  getMachineNetwork(id: string, signal?: AbortSignal) { return this.get<MachineNetwork>(machine(id) + "/network", signal) }
  async setNetworkDefaults(defaults: NetworkDefaults, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.get<{ revision: number }>("system/settings", options.signal)).revision
    return this.mutate<NetworkDefaults & { revision: number }>(
      "system/settings", defaults, { ...options, method: "PATCH", revision })
  }
  getLifecycleStatus(id: string, signal?: AbortSignal) {
    return this.get<LifecycleStatus>(machine(id) + "/lifecycle", signal)
  }
  async setDefaultLifecyclePolicy(policy: LifecyclePolicyPatch, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.get<{ revision: number }>("system/settings", options.signal)).revision
    return this.mutate<{ revision: number; default_lifecycle_revision: number; default_lifecycle_policy: LifecyclePolicy }>(
      "system/settings", { default_lifecycle_policy: policy }, { ...options, method: "PATCH", revision })
  }
  async updateLifecyclePolicy(id: string, policy: LifecyclePolicyPatch, options: MachineWriteOptions & { policyRevision?: number } = {}) {
    const current = options.revision === undefined || options.generation === undefined || options.policyRevision === undefined
      ? await this.getMachine(id, options.signal) : undefined
    const policyRevision = options.policyRevision ?? current?.lifecycle_policy?.desired_revision
    if (policyRevision === undefined) throw new Error("Machine has no lifecycle policy revision")
    return this.mutate(machine(id), { lifecycle_policy: policy, expected_policy_revision: policyRevision,
      expected_generation: options.generation ?? current?.binding_generation },
      { ...options, method: "PATCH", revision: options.revision ?? current?.revision })
  }
  applyDefaultLifecyclePolicy(revision: number, machines: { machine_id: string; expected_revision: number }[], options?: WriteOptions) {
    return this.mutate<PolicyApplication>("lifecycle-policy-applications", { default_policy_revision: revision, machines }, options)
  }
  listRunningLeases(id: string, signal?: AbortSignal) {
    return this.pages<RunningLease>(machine(id) + "/leases", 100, signal)
  }
  async acquireRunningLease(id: string, reason: string, ttlSeconds: number, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.getMachine(id, options.signal)).revision
    return this.mutate<RunningLease>(machine(id) + "/leases",
      { semantics_version: 2, reason, ttl_seconds: ttlSeconds }, { ...options, revision })
  }
  async renewRunningLease(lease: RunningLease, ttlSeconds: number, options: WriteOptions = {}) {
    if (!lease.lease_token) throw new Error("A current running lease token is required")
    const next = await this.mutate<RunningLease>("leases/" + segment(lease.lease_id),
      { lease_token: lease.lease_token, ttl_seconds: ttlSeconds }, { ...options, revision: lease.revision, method: "PATCH" })
    return { ...next, lease_token: lease.lease_token }
  }
  releaseRunningLease(lease: RunningLease, options: WriteOptions = {}) {
    if (!lease.lease_token) throw new Error("A current running lease token is required")
    return this.mutate<RunningLease>("leases/" + segment(lease.lease_id),
      { lease_token: lease.lease_token }, { ...options, revision: lease.revision, method: "DELETE" })
  }
  async withActivity<T>(id: string, reason: string, run: (signal: AbortSignal) => Promise<T>, ttlSeconds = 120): Promise<T> {
    let lease = await this.acquireRunningLease(id, reason, ttlSeconds)
    const progress = new AbortController()
    let timer: ReturnType<typeof setTimeout>
    let renewing = Promise.resolve()
    let closed = false
    const schedule = () => {
      timer = setTimeout(() => {
        renewing = this.renewRunningLease(lease, ttlSeconds).then(next => {
          lease = next
          if (!closed) schedule()
        }).catch(error => progress.abort(error))
      }, ttlSeconds * 1000 / 3)
    }
    schedule()
    let finished = false
    try {
      const result = await run(progress.signal)
      progress.signal.throwIfAborted()
      finished = true
      return result
    } finally {
      closed = true
      clearTimeout(timer!)
      await renewing
      try { await this.releaseRunningLease(lease) } catch (error) { if (finished) throw error }
      if (finished) progress.signal.throwIfAborted()
    }
  }
  getPrivatePacketWakeRule(id: string, source: string, transport: "tcp" | "udp", port: number, signal?: AbortSignal) {
    return this.get<PrivatePacketWakeRule>(packetWakeRule(id, source, transport, port), signal)
  }
  async setPrivatePacketWakeRule(id: string, source: string, transport: "tcp" | "udp", port: number, enabled: boolean, ruleRevision: number, options: MachineWriteOptions = {}) {
    const current = options.revision === undefined || options.generation === undefined ? await this.getMachine(id, options.signal) : undefined
    return this.mutate<PrivatePacketWakeRule>(packetWakeRule(id, source, transport, port), {
      enabled, expected_revision: ruleRevision, expected_generation: options.generation ?? current?.binding_generation,
    }, { ...options, revision: options.revision ?? current?.revision, method: "PUT" })
  }
  getOperation(id: string, signal?: AbortSignal) { return this.get<Operation>(operation(id), signal) }
  listBackupPolicies(signal?: AbortSignal) { return this.pages<BackupPolicy>("backups/policies", 100, signal) }
  listBackups(signal?: AbortSignal) { return this.pages<BackupRun>("backups", 100, signal) }
  getBackup(id: string, signal?: AbortSignal) { return this.get<BackupRun>("backups/" + segment(id), signal) }
  runBackup(policy: string, options?: WriteOptions) {
    return this.mutate<BackupRun>("backups/policies/" + segment(policy) + "/runs", {}, options)
  }
  async retryForkTargets(id: string, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.getOperation(id, options.signal)).revision
    return this.mutate<Operation>(operation(id) + "/retry", {}, { ...options, revision })
  }
  cancelOperation(id: string, options: WriteOptions = {}) {
    return this.mutate<Operation>(operation(id) + "/cancel", {}, options)
  }
  listServices(id: string, signal?: AbortSignal) {
    return this.pages<Service>(machine(id) + "/services", 100, signal)
  }
  getService(id: string, signal?: AbortSignal) { return this.get<Service>(service(id), signal) }
  listDesktopSessions(id: string, signal?: AbortSignal) {
    return this.pages<DesktopSession>(machine(id) + "/desktop-sessions", 100, signal)
  }
  async createDesktopSession(id: string, serviceId: string, ttlSeconds?: number, options: MachineWriteOptions = {}) {
    const current = options.generation === undefined || options.revision === undefined ? await this.getMachine(id, options.signal) : undefined
    return this.mutate<DesktopSession>(machine(id) + "/desktop-sessions", {
      service_id: serviceId, expected_generation: options.generation ?? current?.binding_generation, ttl_seconds: ttlSeconds,
    }, { ...options, revision: options.revision ?? current?.revision })
  }
  closeDesktopSession(id: string, options?: WriteOptions) {
    return this.mutate<DesktopSession>("desktop-sessions/" + segment(id), {}, { ...options, method: "DELETE" })
  }
  desktopSocket(id: string, signal?: AbortSignal) {
    const path = "desktop-sessions/" + segment(id)
    return this.browserSocket(path + "/tunnel", path + "/tunnel-tickets", "sandbox.rfb.v1", signal)
  }
  listSnapshots(id?: string, signal?: AbortSignal) {
    return this.pages<Snapshot>(id ? machine(id) + "/snapshots" : "snapshots", 100, signal)
  }
  getSnapshot(id: string, signal?: AbortSignal) { return this.get<Snapshot>(snapshot(id), signal) }
  listMachines(signal?: AbortSignal) { return this.pages<Machine>("machines", 100, signal) }
  listVolumes(signal?: AbortSignal) { return this.pages<Volume>("volumes", 100, signal) }
  createVolume(spec: VolumeSpec, options?: WriteOptions) { return this.mutate("volumes", spec, options) }
  getVolume(id: string, signal?: AbortSignal) { return this.get<Volume>(volume(id), signal) }
  async growVolume(id: string, capacityBytes: number, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.getVolume(id, options.signal)).revision
    return this.mutate(volume(id), { capacity_bytes: capacityBytes }, { ...options, method: "PATCH", revision })
  }
  async deleteVolume(id: string, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.getVolume(id, options.signal)).revision
    return this.mutate(volume(id), {}, { ...options, method: "DELETE", revision })
  }
  listVolumeSnapshots(id: string, signal?: AbortSignal) {
    return this.pages<VolumeSnapshot>(volume(id) + "/snapshots", 100, signal)
  }
  getVolumeSnapshot(id: string, signal?: AbortSignal) {
    return this.get<VolumeSnapshot & { volume_id: string; volume_revision: number }>(volumeSnapshot(id), signal)
  }
  async createVolumeSnapshot(id: string, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.getVolume(id, options.signal)).revision
    return this.mutate(volume(id) + "/snapshots", {}, { ...options, revision })
  }
  async deleteVolumeSnapshot(id: string, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.getVolumeSnapshot(id, options.signal)).volume_revision
    return this.mutate(volumeSnapshot(id), {}, { ...options, method: "DELETE", revision })
  }
  cloneVolumeSnapshot(id: string, name: string, options?: WriteOptions) {
    return this.mutate(volumeSnapshot(id) + "/clones", { name }, options)
  }
  listVolumeAttachments(id: string, signal?: AbortSignal) {
    return this.pages<VolumeAttachment & { volume_id: string; machine_id: string; binding_id: string }>(
      machine(id) + "/volume-attachments", 100, signal)
  }
  async attachVolume(id: string, spec: VolumeAttachmentSpec, options: MachineWriteOptions = {}) {
    const expectedVolumeRevision = spec.expected_volume_revision ?? (await this.getVolume(spec.volume_id, options.signal)).revision
    return this.machineMutation(id, "volume-attachments", { ...spec, expected_volume_revision: expectedVolumeRevision }, options)
  }
  detachVolume(id: string, volumeRevision: number, options: MachineWriteOptions & { generation: number; revision: number }) {
    return this.mutate("volume-attachments/" + segment(id),
      { expected_volume_revision: volumeRevision, expected_generation: options.generation }, { ...options, method: "DELETE" })
  }
  listWorkers(signal?: AbortSignal) { return this.pages<Worker>("workers", 100, signal) }
  getWorker(id: string, signal?: AbortSignal) { return this.get<Worker>("workers/" + encodeURIComponent(id), signal) }
  getPlacement(operationId: string, signal?: AbortSignal) { return this.get<PlacementReservation>(operation(operationId) + "/placement", signal) }
  setWorkerMode(id: string, mode: WorkerMode, reason: string, revision: number, options?: WriteOptions) {
    return this.mutate<WorkerMaintenance>("workers/" + encodeURIComponent(id) + "/maintenance", { mode, reason }, { ...options, method: "PATCH", revision })
  }
  revokeWorkerEnrollment(id: string, generation: number, reason: string, revision: number, options?: WriteOptions) {
    return this.mutate<{ worker_id: string; revision: number; enrollment_generation: number; enrollment_status: "revoked" }>("workers/" + encodeURIComponent(id) + "/enrollment/revoke", { enrollment_generation: generation, reason }, { ...options, revision })
  }
  listRuntimeProfiles(signal?: AbortSignal) { return this.pages<RuntimeProfile>("runtime-profiles", 100, signal) }
  machineAction(id: string, action: "start" | "stop" | "pause" | "resume" | "wake", generation: number, options: WriteOptions) {
    return this.mutate(machine(id) + "/" + action, { expected_generation: generation }, options)
  }
  private async machineMutation(id: string, suffix: string, body: object, options: MachineWriteOptions = {}) {
    const current = options.revision === undefined || options.generation === undefined
      ? await this.getMachine(id, options.signal) : undefined
    return this.mutate(machine(id) + (suffix ? "/" + suffix : ""),
      { ...body, expected_generation: options.generation ?? current?.binding_generation },
      { ...options, revision: options.revision ?? current?.revision })
  }
  changePower(id: string, action: PowerAction, options?: MachineWriteOptions) {
    return this.machineMutation(id, action, {}, options)
  }
  renameMachine(id: string, name: string, options?: MachineWriteOptions) {
    return this.machineMutation(id, "", { name }, { ...options, method: "PATCH" })
  }
  deleteMachine(id: string, options: MachineWriteOptions = {}) {
    return this.machineMutation(id, "", {}, { ...options, method: "DELETE" })
  }
  startExec(id: string, spec: ExecSpec, options?: WriteOptions) {
    return this.mutate<ExecSession>(machine(id) + "/execs", spec, options)
  }
  async terminateExec(id: string, signal?: AbortSignal): Promise<ExecSession> {
    return this.json<ExecSession>("execs/" + segment(id), { method: "DELETE", signal })
  }
  standby(id: string, activityPolicy?: ActivityPolicy, options?: MachineWriteOptions) {
    return this.machineMutation(id, "standby", { activity_policy: activityPolicy }, options)
  }
  hibernate(id: string, activityPolicy?: ActivityPolicy, options?: MachineWriteOptions) {
    return this.machineMutation(id, "hibernate", { activity_policy: activityPolicy }, options)
  }
  startTask(id: string, spec: TaskSpec, options?: MachineWriteOptions) {
    return this.machineMutation(id, "tasks", spec, options)
  }
  getTask(id: string, signal?: AbortSignal) { return this.get<Task>(task(id), signal) }
  async cancelTask(id: string, graceSeconds = 5, options: WriteOptions = {}) {
    let revision = options.revision
    if (revision === undefined) {
      const current = await this.getTask(id, options.signal)
      revision = (await this.getMachine(current.machine_id, options.signal)).revision
    }
    return this.mutate(task(id) + "/cancel", { grace_seconds: graceSeconds }, { ...options, revision })
  }
  capture(id: string, purpose: "clone" | "recovery", label: string, { captureMode, managedAutomations, ...options }: MachineWriteOptions & { captureMode?: CaptureMode; managedAutomations?: boolean } = {}) {
    return this.machineMutation(id, "snapshots", { purpose, label, capture_mode: captureMode, managed_automations: managedAutomations }, options)
  }
  checkpoint(id: string, label = "", { managedAutomations, ...options }: MachineWriteOptions & { managedAutomations?: boolean } = {}) {
    return this.machineMutation(id, "snapshots", { label, capture_mode: "vm", managed_automations: managedAutomations }, options)
  }
  clone(id: string, childName: string, options?: MachineWriteOptions) {
    return this.machineMutation(id, "clones", { child_name: childName, copy_policy: "managed_clean" }, options)
  }
  async fork(id: string, childName: string, { requireIndependent, memoryForkBackend, isolated, deleteAfter, visibility, ...options }: MachineWriteOptions & { requireIndependent?: boolean; memoryForkBackend?: MemoryForkBackend; isolated?: boolean; deleteAfter?: SpecDeleteAfter; visibility?: MachineVisibility } = {}) {
    if (memoryForkBackend && !requireIndependent) throw new TypeError("memoryForkBackend requires requireIndependent: true")
    return this.machineMutation(id, "forks", { child_name: childName, require_independent: requireIndependent || undefined, memory_fork_backend: memoryForkBackend, isolated, delete_after: deleteAfter, visibility }, options)
  }
  forkBatch(id: string, request: ForkBatch, options?: MachineWriteOptions) {
    return this.machineMutation(id, "fork-batches", { require_independent: true, ...request }, options)
  }
  restore(snapshotID: string, name: string, { volumeRestorePolicy, managedAutomations, isolated, spec, ...options }: SnapshotRestoreOptions = {}) {
    return this.mutate("restores", { snapshot_id: snapshotID, name, volume_restore_policy: volumeRestorePolicy,
      managed_automations: managedAutomations, isolated, spec: spec instanceof MachineSpecBuilder ? spec.build() : spec }, options)
  }
  rollbackVM(id: string, snapshotID: string, volumeRestorePolicy: VolumeRestorePolicy = "clone_conflicts", options?: MachineWriteOptions) {
    return this.machineMutation(id, "rollback", { snapshot_id: snapshotID, volume_restore_policy: volumeRestorePolicy }, options)
  }
  listTokens(signal?: AbortSignal) { return this.pages<Token>("tokens", 100, signal) }
  issueToken(spec: TokenSpec, options?: WriteOptions) { return this.mutate<Token>("tokens", spec, options) }
  revokeToken(id: string, revision: number, options: WriteOptions = {}) {
    return this.mutate<{ token_id: string; revision: number; status: "revoked" }>(
      "tokens/" + segment(id), {}, { ...options, method: "DELETE", revision }
    )
  }
  async expose(id: string, spec: ServiceSpec, options: WriteOptions = {}) {
    const revision = options.revision ?? (await this.getMachine(id, options.signal)).revision
    return this.mutate(machine(id) + "/services", spec, { ...options, revision })
  }
}

/** A browser client using same-origin cookies or the provided bearer credential. */
export class BrowserClient extends Client {}
