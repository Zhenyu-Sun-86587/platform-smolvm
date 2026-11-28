# Phase 3 SDK 和管理 MCP 方法台账

M04a 以当前管理 API、M01 v1 Guest relay 和 M12-base 快照注册为基线。表中的 Python 方法同时适用于 `Client` 和 `AsyncClient`，TypeScript 方法同时适用于 `NodeClient` 和 `BrowserClient`，另有标注时按标注使用。旧平铺方法继续公开。路径均以 `/v1` 为前缀，具体请求体及返回字段见公共定义。[OpenAPI](../../api/openapi.yaml)

## 管理入口

| 方法与 API | 返回、预置条件和行为 | Python 同步／异步 | TypeScript Node／Browser | MCP | CLI／Web |
| --- | --- | --- | --- | --- | --- |
| 查询 control `GET /control` | Control epoch、实例、版本和实际能力 | `get("control")`、`intent()` | `control()`、`intent()` | `get_control` | 适用 |
| 创建 `POST /machines` | `202` + Operation，epoch/key | `machines.create` | `machines.create` | `create_machine` | 适用 |
| 列表 `GET /machines` | Machine 页，默认 100，游标用上一页的 `next_cursor` | `machines.list` | `machines.list`、`machines.listPage` | `list_machines` | 适用 |
| 查询 `GET /machines/{machine}` | Machine 视图含 revision、binding generation、运行和能力状态 | `machines.get` | `machines.get` | `get_machine` | 适用 |
| 开机、停机、暂停、继续、唤醒、Standby、Hibernate `POST /machines/{machine}/{action}` | Operation，epoch/key/revision/generation，按实际能力接收行为 | `machines.action`；`machines.standby`、`machines.hibernate` | `machines.power`；`standby`、`hibernate` 可传活动策略 | `change_power` 支持 start、stop、standby、wake、hibernate | 适用 |
| 删除 `DELETE /machines/{machine}` | Operation，epoch/key/revision/generation；普通 managed System 先停机 | `machines.delete` | `machines.delete` | `delete_machine` | 适用 |
| 单机原始 VM Fork `POST /machines/{machine}/forks` | Operation；独立模式与内存后端选择显式传递 | `machines.fork` | `machines.fork` | 批量入口 | 适用 |
| 原始 VM 批量 Fork `POST /machines/{machine}/fork-batches` | Operation 含子项与已提交效果；epoch/key/revision/generation | `machines.fork_batch` | `machines.forkBatch` | `fork_batch` | 适用 |
| Clone `POST /machines/{machine}/clones` | Operation，保持原 Clone 模式 | `machines.clone` | `clone` | — | 适用 |
| 机器资源 `GET /machines/{machine}/resources` | 当前规格、观测和资源能力 | `machines.resources` | `getMachineResources` | — | 适用 |
| Resize `PATCH /machines/{machine}` | Operation，保留资源约束与 revision/generation | `machines.configure_resources` | `configureResources` | — | 适用 |
| 指标 `GET /machines/{machine}/metrics`、`GET /system/metrics` | 机器／平台观测和执行标识 | `machines.metrics`、`get_system_metrics` | `getMachineMetrics`、`getSystemMetrics` | — | 适用 |
| 列表 `GET /operations` | Operation 页，游标复用 | `operations.list` | `operations.list`、`operations.listPage` | — | 适用 |
| 查询 `GET /operations/{op}` | Operation 保留 `state/effect/error/result/children` | `operations.get` | `operations.get` | `get_operation` | 适用 |
| 等待终态，轮询 `GET /operations/{op}` | 观察到成功、失败、取消或需恢复时返回原 Operation；本地截止和取消只结束观察 | `operations.wait`、旧 `wait_operation` | `operations.wait`、旧 `waitOperation` | `wait_operation` | 适用 |
| 等待成功，轮询 `GET /operations/{op}` | 失败、部分、未知效果或取消产生结构化异常，保留 Operation 和子项；默认 180 秒 | `operations.wait_success` | `operations.waitSuccess` | `wait_operation(success=true)` | CLI 有 `--strict-result` |
| 取消 `POST /operations/{op}/cancel` | 显式远端意图，epoch/key；按状态决定是否受理，已提交子项仍可查询 | `operations.cancel` | `operations.cancel` | `cancel_operation` | 适用 |
| 重试 `POST /operations/{op}/retry` | epoch/key + Operation revision，沿用原回执，适用于保留切点的 Fork 和可重试的快照传输 | `operations.retry_fork_targets` | `retryForkTargets` | — | 适用 |
| 放置 `GET /operations/{op}/placement` | 该 Operation 的 Worker 选择和约束 | `operations.placement` | `getPlacement` | — | 适用 |
| 对账 `POST /operations/{op}/reconcile` | `recovery_required` 路径，返回原 Operation | HTTP 公开，专用封装待确认 | HTTP 公开，专用封装待确认 | — | 适用 |
| 追踪事件 `GET /events` | SSE，按 Last-Event-ID 续接并去重；410 后重新读取当前状态 | `events`、`event_stream` | `events`、`followEvents` | — | Web 适用 |
| 提交 Task `POST /machines/{machine}/tasks` | 先得 Operation，再从 `result.task_id` 取 Task ID；epoch/key/revision，Task key 默认沿用意图 key | `tasks.start` | `tasks.start` | `start_task` | 适用 |
| Task 列表 `GET /machines/{machine}/tasks` | Task 页含绑定代际 | `tasks.list` | `tasks.list`、`tasks.listPage` | `list_tasks` | 适用 |
| Task 查询 `GET /tasks/{task}` | Task 状态、退出码、信号、输出索引；可读性受当前绑定影响 | `tasks.get` | `tasks.get` | `get_task` | 适用 |
| Task 观察，轮询 `GET /tasks/{task}` | 本地等待观察独立进程结果 | `tasks.wait`、`tasks.wait_success` | `tasks.wait` | `get_task` | 适用 |
| Task 输出 `GET /tasks/{task}/output` | 每流默认 64 KiB，`stdout` 默认，`offset` 从零开始；继续用 `next` 并处理 `gap/complete` | `tasks.read_output`、`tasks.output` | `tasks.readOutput`、`tasks.output` | `read_task_output` | 适用 |
| Task 取消 `POST /tasks/{task}/cancel` | 新 Operation；epoch/key + 机器 revision，服务端取 Task 保存的绑定代际 | `tasks.cancel` | `tasks.cancel` | `cancel_task` | 适用 |
| 提交 Exec `POST /machines/{machine}/execs`；兼容 `POST …/exec` | 返回 Exec handle 与可用输出，epoch/key，支持 revision；执行时限上界 86400 秒，启动响应等待上界 30 秒 | `execs.start` | `execs.start` | `exec_guest` | 适用 |
| Exec 列表 `GET /machines/{machine}/execs` | Exec 页 | `execs.list` | `execs.list`、`execs.listPage` | `list_execs` | 适用 |
| Exec 查询及等待 `GET /execs/{exec}` | `done`、state、退出码；退出码表示进程结果 | `execs.get`、`execs.wait`、`execs.wait_success` | `execs.get`、`execs.wait` | `get_exec` | 适用 |
| Exec 输出 `GET /execs/{exec}/output` | 默认 64 KiB，上限 512 KiB；按 `next` 补读 stdout/stderr 或 PTY，`gap` 为已丢弃范围；`done` 后继续读到 `end` | `execs.read_output`、`execs.output` | `execs.readOutput`、`execs.output` | `read_exec_output` | 适用 |
| Exec 输入 `POST /execs/{exec}/stdin` | 有序输入，`seq` 从 1 起 | `execs.stdin` | PTY attach 流 | — | 适用 |
| Exec resize `POST /execs/{exec}/resize` | PTY 尺寸更新 | `execs.resize` | PTY attach 流 | — | 适用 |
| Exec 连接 `POST /execs/{exec}/attach-ticket`、`GET /execs/{exec}/attach` | 单用票据和 `sandbox.terminal.v1` 字节／控制帧 | `tunnel` 保留原通用 WebSocket 入口 | `execs.attach` | — | 适用 |
| Exec 终止 `DELETE /execs/{exec}` | 服务器校验会话所有者和当前绑定，继续查询同一 Exec ID | `execs.cancel` | `execs.terminate` | `terminate_exec` | 适用 |
| 列目录 `GET /machines/{machine}/files/list` | 默认 100 条，支持游标；native 默认 `/`，旧路径默认 `/workspace`，显式访问可唤醒 | `files.list` | `files.list`、`files.listPage` | `list_files` | 适用 |
| 读活文件 `GET /machines/{machine}/files?path=…` | HTTP 200 字节流；native 上限 4 GiB；SDK 区间可从流头跳过字节，重开时取当前文件 | `files.download`；旧 `download_file` | `files.download`、`files.read`；Node `downloadToPath` | `read_file`，默认 64 KiB、单页至 1 MiB、偏移至 16 MiB | 适用 |
| 写活文件 `PUT /machines/{machine}/files?path=…` | 64 MiB 原始字节入口，epoch/key，支持 revision；返回路径、大小、SHA-256、upload ID；未知时校验原路径和摘要 | `files.upload`、`files.upload_bytes` | `files.upload` 接 Blob／流；Node `uploadFromPath` | `write_file`，Base64 数据解码后至 1 MiB，显式 revision | 适用 |

同步 Python 支持 context manager 和 `close`，异步入口使用异步 HTTP、async context manager 和异步关闭。Node 入口有连接时限与本机路径 helper，要求 Node 20.3 或以上。Browser 使用平台 fetch 和 Blob，连接阶段由浏览器管理，流式上传取决于浏览器和连接协议。单次请求与累计观察有独立时限。网络断开后的写入保留原 method、path、epoch、key 和已收到的回执 ID，恢复查询沿用原意图。HTTP 栈重传也应使用同一幂等键。PTY 和 Task/Exec 输出各走各自协议，当前活文件流受执行与文件可变性约束。MCP 单次结构化响应上限为 4 MiB，大输出使用游标或偏移分页。

## 已有领域与阶段边界

| 领域方法 | Python 同步／异步 | TypeScript Node／Browser | 结果与接入状态 |
| --- | --- | --- | --- |
| Snapshot list、get、普通 capture、STP checkpoint、restore、原地 rollback | `snapshots.list/get/capture/checkpoint/restore`、`machines.rollback` | `listSnapshots/getSnapshot/capture/checkpoint/restore/rollbackVM` | 既有，保留 managed_tasks／VM 差异和 reader、generation 约束 |
| Snapshot delete | 专用封装待 M04b | `snapshots.delete` | Operation，依赖快照 revision、引用和存储状态 |
| Snapshot 版本列表、分段保存、切 current、固定版本恢复 | `snapshots.versions/create/set_current_version/restore_version` | `snapshots.versions/create/setCurrentVersion/restore` | M12-base，版本列表与 CAS 结果或 Operation；SDK 向服务器传递名称、staged 和固定版本，能力或 revision 拒绝保持可见 |
| Snapshot archive、unarchive、transfer | `snapshots.archive/unarchive/transfer` | `snapshots.archive/unarchive/transfer` | M12-base，返回原 Operation 或传输状态、attempt、字节进度；仍以服务器的已发布副本和 reader 为准 |
| Volume list、get、create、grow、delete；Volume snapshot list/create/get/delete/clone；attachment list/attach/detach | `volumes.list/get/create/grow/delete`、`list_snapshots/create_snapshot/get_snapshot/delete_snapshot/clone_snapshot/list_attachments/attach/detach` | `listVolumes/getVolume/createVolume/growVolume/deleteVolume`、`listVolumeSnapshots/createVolumeSnapshot/getVolumeSnapshot/deleteVolumeSnapshot/cloneVolumeSnapshot/listVolumeAttachments/attachVolume/detachVolume` | 既有，返回页／卷／快照／挂载或 Operation，代际和唯一写者条件沿用；CLI、Web 按现有入口 |
| 备份 list、get、policy list、policy run | `backups.list/get/list_policies/run` | `listBackups/getBackup/listBackupPolicies/runBackup` | 安装级备份，现有只读计划与运行；机器级 schedule_get/set/clear、trigger/list/delete/restore 由 M12 补齐后交 M04b |
| Worker list/get、maintenance、撤销 enrollment、runtime profiles list | `workers.list/get/set_mode/revoke_enrollment`、`list_runtime_profiles` | `listWorkers/getWorker/setWorkerMode/revokeWorkerEnrollment/listRuntimeProfiles` | 既有，实际节点与可放置性；`regions.list` 的领域组织待 M04b |
| 运行中 lease list/acquire/renew/release、lifecycle get/update、应用默认策略 | `machines.running_leases/acquire_running_lease/renew_running_lease/release_running_lease/lifecycle/update_lifecycle_policy`、`apply_default_lifecycle_policy` | `listRunningLeases/acquireRunningLease/renewRunningLease/releaseRunningLease/getLifecycleStatus/updateLifecyclePolicy/applyDefaultLifecyclePolicy` | 既有，资源版本及持有证据仍可观察；CLI、Web 适用 |
| 私网 list、单机 network get、defaults、packet wake rule get/set | `networks.list/get_machine/set_defaults/get_wake_rule/set_wake_rule` | `listPrivateNetworks/getMachineNetwork/setNetworkDefaults/getPrivatePacketWakeRule/setPrivatePacketWakeRule` | 既有，M11 新端口、proxy、domain、policy 由 M04b 接入 |
| Service list/get/expose；桌面 session list/create/close/connect | `services.list/get/expose`、`desktop.list/create/close/connect` | `listServices/getService/expose`、`listDesktopSessions/createDesktopSession/closeDesktopSession/desktopSocket` | 既有，M09 Computer Use 与 M11 命名代理是后续领域 |
| 个人 API key list/create/delete | `tokens.list/issue/revoke` | `listTokens/issueToken/revokeToken` | 既有，创建返回一次性明文，列表为元数据；CLI、Web 适用 |
| Guest identity、credential、original operation lookup | `GuestClient()/AsyncGuestClient()` 的 `identity`、自动凭据、`operations.by_intent` | Node 的 `GuestClient.identity`、自动凭据、`recoverOperation` | M01 使用 Linux AF_VSOCK；Node relay bridge 需要 Python 3.8+；旧 Python 显式 token 继续支持；Browser 和管理 MCP 走管理凭据 |
| Guest machine read/list/create/fork/stop/delete、Exec、Task、files | Guest 的 `machines`、`execs.run`、`tasks`、`files` | Node Guest 的授权资源入口，relay 专用 `guestExec/guestTask/guestTaskOutput` | Guest 自动 grant 约束目标和执行；M01 CLI 有对应 `guest` 子命令；运行中 self-delete 待后端 |
| 设备申请、状态、批准、兑换、取消、设备 list/get/revoke；Guest grants list/create/credential/revoke | 专用管理封装待 M04b | 专用管理封装待 M04b | M01 已注册；设备 CLI／Web 和 Guest 中继已可用；认证流程保持各自的证明和 scope |
| Credential account capabilities/list/get/save/update/delete、默认或单机 selection get/set、GitHub OAuth | 待 M04b | 待 M04b | M03-base 已注册 `/credential-accounts`、`/credential-account-selections`、机器 selection 和 GitHub OAuth；只回元数据，CLI 基础已交付 |
| Env/Secret catalog、set、remove、move、machine get/put | 待 M04b | 待 M04b | M03-base 已注册 `/environment`、`/machines/{machine}/environment`；秘密值不回读，按实际作用域和环境修订接入 |

## 对标缺口与归属

| 具体方法 | M04a 台账与下一入口 |
| --- | --- |
| `usage` | 已有机器和系统 metrics。统一 usage 返回和名称待 M04b 对齐实际计量范围。 |
| `suggest_name` | M04b 接入任务期实际提供的命名接口。 |
| `delete_self` | M01 当前禁止运行中自删；继续等待可持久推进的停止、删除 Operation。 |
| `set_auto_suspend_timeout`、`set_auto_hibernate_timeout` | 既有 lifecycle 读写；M10 固定每种空闲行为与 0 的清除语义。 |
| `set_idle_ignore_outbound` | M10/M11 冻结真实 activity accounting。 |
| `set_delete_after` | M10 冻结到期秒数或 UTC cron 和删除 Operation。 |
| `set_ssh`、`set_bot_protection` | M11 冻结入口撤销与入站验证能力。 |
| `set_rdp`、RDP reset password | 当前 Linux 范围排除 Windows RDP；M09 提供独立桌面能力。 |
| `machines.files` mkdir/rename/delete/copy、`machines.fs` stat/exists/realpath/byte-path、流式保存视图 | M08 冻结 live/saved、路径和读取器合同，M04a 覆盖当前活文件 list/get/put。 |
| `machines.computer` screenshot/click/key/resize、适配器 | M09。 |
| `machines.ports` publish/list/delete，`machines.proxies` default/named，`domains` CRUD | M11。 |
| `machines.agents` start/send/events/interrupt/close/run/runs、Session Branch | M05 稳定接口后接 M04b，与原始 VM Fork 各用自己的对象和合同。 |
| Backup `schedule_get/set/clear`、`trigger/list/delete/restore` | 保留安装级接口；M12 后段冻结机器级计划和恢复。 |
| Snapshot `unarchive` | M12-base 已接；Silo 与新发行 Bundle 按环境单独验证。 |
| `account.get/config/link_ssh_key`、`machine_tokens.create` | M01/M02 现有个人身份、SSH 和 Grant；M04b 按实际 API 补公共对象和配置。 |
| `regions.list` | 基于真实 Worker、zone 和可放置能力，M14/M04b 对齐。 |
| `integrations` connect/list/tools/events | M06 实际 provider 确定后由 M04b 接入。 |
| Automation、Spec 应用和迁移方法 | 分别跟随 M07、M10、M13 的稳定路由、Operation 和 capability。 |
| `orgs`、`teams`、计费、egress、sharing；浏览器／移动专项产品 | 按主计划范围排除或暂缓。现有 TS Browser 管理客户端属于 M04a。 |
