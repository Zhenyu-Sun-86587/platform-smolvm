# Phase 3 SDK 和管理 MCP 方法台账

本台账覆盖 M04a 的公共传输与管理入口，以及 M04b 在稳定领域 API 上发布的方法。表中的 Python 方法同时适用于 `Client` 和 `AsyncClient`，TypeScript 方法同时适用于 `NodeClient` 和 `BrowserClient`，另有标注时按标注使用。旧平铺方法继续公开。路径均以 `/v1` 为前缀，具体请求体及返回字段见公共定义。[OpenAPI](../../api/openapi.yaml)

## 管理入口

| 方法与 API | 返回、预置条件和行为 | Python 同步／异步 | TypeScript Node／Browser | MCP | CLI／Web |
| --- | --- | --- | --- | --- | --- |
| 查询 control `GET /control` | Control epoch、实例、版本和实际能力 | `get("control")`、`intent()` | `control()`、`intent()` | `get_control` | 适用 |
| 创建 `POST /machines` | `202` + Operation，epoch/key | `machines.create` | `machines.create` | `create_machine` | 适用 |
| 列表 `GET /machines` | Machine 页，默认 100，游标用上一页的 `next_cursor` | `machines.list` | `machines.list`、`machines.listPage` | `list_machines` | 适用 |
| 查询 `GET /machines/{machine}` | Machine 视图含 revision、binding generation、运行和能力状态 | `machines.get` | `machines.get` | `get_machine` | 适用 |
| 开机、停机、暂停、继续、唤醒、Standby、Hibernate `POST /machines/{machine}/{action}` | Operation，epoch/key/revision/generation，按实际能力接收行为 | `machines.action`，`machines.standby`、`machines.hibernate` | `machines.power`，`standby`、`hibernate` 可传活动策略 | `change_power` 支持 start、stop、standby、wake、hibernate | 适用 |
| 删除 `DELETE /machines/{machine}` | Operation，epoch/key/revision/generation，普通 managed System 先停机 | `machines.delete` | `machines.delete` | `delete_machine` | 适用 |
| 单机原始 VM Fork `POST /machines/{machine}/forks` | Operation，独立模式与内存后端选择显式传递 | `machines.fork` | `machines.fork` | 批量入口 | 适用 |
| 原始 VM 批量 Fork `POST /machines/{machine}/fork-batches` | Operation 含子项与已提交效果，epoch/key/revision/generation | `machines.fork_batch` | `machines.forkBatch` | `fork_batch` | 适用 |
| Clone `POST /machines/{machine}/clones` | Operation，保持原 Clone 模式 | `machines.clone` | `clone` | — | 适用 |
| 机器资源 `GET /machines/{machine}/resources` | 当前规格、观测和资源能力 | `machines.resources` | `getMachineResources` | — | 适用 |
| Resize `PATCH /machines/{machine}` | Operation，保留资源约束与 revision/generation | `machines.configure_resources` | `configureResources` | — | 适用 |
| 指标 `GET /machines/{machine}/metrics`、`GET /system/metrics` | 机器执行和单 Worker 或官方 runtime 的被动观测，另有对应范围的平台计数。保留 `source/scope/availability/issues`，Worker 范围歧义时返回 unavailable。 | `machines.usage`、`account.usage`，兼容 `machines.metrics`、`get_system_metrics` | `machines.usage`、`account.usage`，兼容旧 metrics | `get_system_usage` | CLI／Web 指标 |
| 列表 `GET /operations` | Operation 页，游标复用 | `operations.list` | `operations.list`、`operations.listPage` | — | 适用 |
| 查询 `GET /operations/{op}` | Operation 保留 `state/effect/error/result/children` | `operations.get` | `operations.get` | `get_operation` | 适用 |
| 等待终态，轮询 `GET /operations/{op}` | 观察到成功、失败、取消或需恢复时返回原 Operation，本地截止和取消只结束观察 | `operations.wait`、旧 `wait_operation` | `operations.wait`、旧 `waitOperation` | `wait_operation` | 适用 |
| 等待成功，轮询 `GET /operations/{op}` | 失败、部分、未知效果或取消产生结构化异常，保留 Operation 和子项，默认 180 秒 | `operations.wait_success` | `operations.waitSuccess` | `wait_operation(success=true)` | CLI 有 `--strict-result` |
| 取消 `POST /operations/{op}/cancel` | 显式远端意图，epoch/key，按状态决定是否受理，已提交子项仍可查询 | `operations.cancel` | `operations.cancel` | `cancel_operation` | 适用 |
| 重试 `POST /operations/{op}/retry` | epoch/key + Operation revision，沿用原回执，适用于保留切点的 Fork、可重试快照传输和可重试的原迁移 | `operations.retry_fork_targets` | `retryForkTargets` | — | 适用 |
| 放置 `GET /operations/{op}/placement` | 该 Operation 的 Worker 选择和约束 | `operations.placement` | `getPlacement` | — | 适用 |
| 对账 `POST /operations/{op}/reconcile` | `recovery_required` 路径，返回原 Operation | `operations.reconcile`／`migrations.reconcile` | 迁移及通用 Operation 对账入口 | — | 适用 |
| 追踪事件 `GET /events` | SSE，按 Last-Event-ID 续接并去重，410 后重新读取当前状态 | `events`、`event_stream` | `events`、`followEvents` | — | Web 适用 |
| 提交 Task `POST /machines/{machine}/tasks` | 先得 Operation，再从 `result.task_id` 取 Task ID，epoch/key/revision，Task key 默认沿用意图 key | `tasks.start` | `tasks.start` | `start_task` | 适用 |
| Task 列表 `GET /machines/{machine}/tasks` | Task 页含绑定代际 | `tasks.list` | `tasks.list`、`tasks.listPage` | `list_tasks` | 适用 |
| Task 查询 `GET /tasks/{task}` | Task 状态、退出码、信号、输出索引，可读性受当前绑定影响 | `tasks.get` | `tasks.get` | `get_task` | 适用 |
| Task 观察，轮询 `GET /tasks/{task}` | 本地等待观察独立进程结果 | `tasks.wait`、`tasks.wait_success` | `tasks.wait` | `get_task` | 适用 |
| Task 输出 `GET /tasks/{task}/output` | 每流默认 64 KiB，`stdout` 默认，`offset` 从零开始，继续用 `next` 并处理 `gap/complete` | `tasks.read_output`、`tasks.output` | `tasks.readOutput`、`tasks.output` | `read_task_output` | 适用 |
| Task 取消 `POST /tasks/{task}/cancel` | 新 Operation，epoch/key + 机器 revision，服务端取 Task 保存的绑定代际 | `tasks.cancel` | `tasks.cancel` | `cancel_task` | 适用 |
| 提交 Exec `POST /machines/{machine}/execs`，兼容 `POST …/exec` | 返回 Exec handle 与可用输出，epoch/key，支持 revision，执行时限上界 86400 秒，启动响应等待上界 30 秒 | `execs.start` | `execs.start` | `exec_guest` | 适用 |
| Exec 列表 `GET /machines/{machine}/execs` | Exec 页 | `execs.list` | `execs.list`、`execs.listPage` | `list_execs` | 适用 |
| Exec 查询及等待 `GET /execs/{exec}` | `done`、state、退出码，退出码表示进程结果 | `execs.get`、`execs.wait`、`execs.wait_success` | `execs.get`、`execs.wait` | `get_exec` | 适用 |
| Exec 输出 `GET /execs/{exec}/output` | 默认 64 KiB，上限 512 KiB，按 `next` 补读 stdout/stderr 或 PTY，`gap` 为已丢弃范围，`done` 后继续读到 `end` | `execs.read_output`、`execs.output` | `execs.readOutput`、`execs.output` | `read_exec_output` | 适用 |
| Exec 输入 `POST /execs/{exec}/stdin` | 有序输入，`seq` 从 1 起 | `execs.stdin` | PTY attach 流 | — | 适用 |
| Exec resize `POST /execs/{exec}/resize` | PTY 尺寸更新 | `execs.resize` | PTY attach 流 | — | 适用 |
| Exec 连接 `POST /execs/{exec}/attach-ticket`、`GET /execs/{exec}/attach` | 单用票据和 `sandbox.terminal.v1` 字节／控制帧 | `tunnel` 保留原通用 WebSocket 入口 | `execs.attach` | — | 适用 |
| Exec 终止 `DELETE /execs/{exec}` | 服务器校验会话所有者和当前绑定，继续查询同一 Exec ID | `execs.cancel` | `execs.terminate` | `terminate_exec` | 适用 |
| 列目录 `GET /machines/{machine}/files/list` | 默认 100 条，支持游标，native 默认 `/`，旧路径默认 `/workspace`，显式访问可唤醒 | `files.list` | `files.list`、`files.listPage` | `list_files` | 适用 |
| 读活文件 `GET /machines/{machine}/files?path=…` | HTTP 200 字节流，native 上限 4 GiB，SDK 区间可从流头跳过字节，重开时取当前文件 | `files.download`，旧 `download_file` | `files.download`、`files.read`，Node `downloadToPath` | `read_file`，默认 64 KiB、单页至 1 MiB、偏移至 16 MiB | 适用 |
| 写活文件 `PUT /machines/{machine}/files?path=…` | 64 MiB 原始字节入口，epoch/key，支持 revision，返回路径、大小、SHA-256、upload ID，未知时校验原路径和摘要 | `files.upload`、`files.upload_bytes` | `files.upload` 接 Blob／流，Node `uploadFromPath` | `write_file`，Base64 数据解码后至 1 MiB，显式 revision | 适用 |

同步 Python 支持 context manager 和 `close`，异步入口使用异步 HTTP、async context manager 和异步关闭。Node 入口有连接时限与本机路径 helper，要求 Node 20.3 或以上。Browser 使用平台 fetch 和 Blob，连接阶段由浏览器管理，流式上传取决于浏览器和连接协议。单次请求与累计观察有独立时限。网络断开后的写入保留原 method、path、epoch、key 和已收到的回执 ID，恢复查询沿用原意图。HTTP 栈重传也应使用同一幂等键。PTY 和 Task/Exec 输出各走各自协议，当前活文件流受执行与文件可变性约束。MCP 单次结构化响应上限为 4 MiB，大输出使用游标或偏移分页。

## 账户、设备和 Guest 授权

| 方法或协议 | Python 同步／异步 | TypeScript Node／Browser | 参数、返回和适用性 |
| --- | --- | --- | --- |
| 个人账户、配置、当前设备 SSH key | `account.get/config/ssh_key/link_ssh_key` | `account.get/config/sshKey/linkSshKey` | 本人、真实模板与 placement。未设置个人默认 template/zone 时为 null。SSH key 写入要求当前设备凭据，可用同一设备幂等绑定或替换。CLI／Web 现有账户与设备流程，MCP `get_account_configuration`。 |
| 地域与放置 | `regions.list` | `regions.list` | 基于 `GET /account/config` 的 Worker、可用模板、route domain、拒绝原因与可空 default_zone。另保留 Worker 页和 runtime profile 公共查询。 |
| 个人 API key 与 Guest 凭据 | `tokens.list/issue/revoke`，`guest_grants.list/create/credential/revoke`、`machine_tokens` | `apiKeys.list/listPage/create/delete`，`guestGrants`、`machineTokens` | API key 仅首次返回明文。显式 Guest credential 要求当前运行绑定和 1–600 秒 TTL。自动 Guest 通过独立 relay 证明，自动 bearer 上限五分钟。 |
| 设备审批及设备目录 | `device_authorizations.start/status/review/decide/exchange/cancel`，`devices.list/get/revoke` | `devices.start/status/review/decide/exchange/cancel`，`devices` | 首次申请使用 SHA-256 challenge，轮询及兑换用原 proof。默认建议轮询两秒。复核和审批使用 Web session，审批写入携带 CSRF 与原意图。已登录设备续领可用原设备身份。 |
| 运行中 Guest 自删与原回执 | `GuestClient.delete_self`、`AsyncGuestClient.delete_self`，管理查询 `operations.guest_self_delete` | `GuestClient.deleteSelf`，管理查询 `operations.guestSelfDelete` | Linux 本机 relay，显式确认且目标由 Worker 证明。当前执行连接可随停机中断。以原幂等坐标通过管理路径查询唯一删除 Operation。CLI `guest delete-self`。 |
| Guest 本地设备发现、提交、读结果、查回执 | `GuestClient.local_bridge`、`AsyncGuestClient.local_bridge` | Node `GuestClient.localBridge`，`./node` 公共导出 | 四条 attested relay 路径，只有自动 `local_bridge.read` self grant。需活跃且明确的设备、权限与限额。原 `request_id/grant_id` 用于续领及查回执。source binding 明确标记 bound、unbound 或 unverified。CLI 适用。 |
| Guest Git 权限 | Guest `git.credentials.use` | Node Guest grant／relay 接入为基础能力 | `POST /git-credentials` 只由可信 Guest relay 提供，固定当前机器与 GitHub HTTPS。无匹配账户时为 204。管理 SDK 的账户元数据与 Guest helper 的凭据响应各走相应身份。沿用 M03 合成 TLS Git 路径证据。 |
| Credential account CRUD、真实 capability | `credential_accounts.list/get/save/update/delete/capabilities` | `credentialAccounts.list/get/create/update/delete/capabilities` | 账户写入取 `If-Control-Epoch/Idempotency-Key`，更新／删除取账户 revision。密封版本与 CAS revision 独立。未配置 OAuth 仍可使用手工 PAT，能力读取返回实际 reason。 |
| Credential account 默认／单机选择与 OAuth | `credential_accounts.get_selection/set_selection/start_github_login/github_login` | `credentialAccounts.getSelection/setSelection/startGitHubLogin/gitHubLogin` | Selection PUT 在 body 带 revision，初始 0，返回保存值。GET 附 `effective.source/account`。浏览器登录用原 login ID 查询，真实授权受安装配置约束。 |
| Env／Secret 目录和条目 | `environment.catalog`，`env.list/set/remove/move`、`secrets.list/set/remove/move` | `environment.catalog`，`env.list/set/remove/move`、`secrets.list/set/remove/move` | scope 为 global 或 unattached。目录初始 revision 1，更新使用条件写入。环境变量可读，Secret 值只写，host-bound 字段适用于 Secret，返回同步状态和可对账失败码。 |
| 单机环境与 host-bound trust | `environment.get_machine/put_machine/get_host_bound_trust/install_host_bound_trust` | `environment.machine/configure/hostBoundTrust/installHostBoundTrust` | 环境响应分 catalog/machine revision。安装 CA 要当前机器 revision、执行 epoch 和明确确认。GET 报告未配置／不可用／待执行等状态。Boot、任务、Exec 和 Computer 应用回执保留环境修订。 |
| Composio 连接、工具和结果 | `composio`／`integrations` | `composio`／`integrations` | 公开连接生命周期、机器绑定、工具／触发器 catalogue、原 execution 和 provider log，以及安装级项目状态、usage 与 webhook 注册。执行使用稳定 execution ID 和幂等意图，遇未知结果查询原 execution。外部账号、真实 OAuth、模型和发布环境分别验收。 |

## 机器配置、网络、Spec 与桌面

| 方法或协议 | Python 同步／异步 | TypeScript Node／Browser | 参数、返回和适用性 |
| --- | --- | --- | --- |
| 名称建议与重命名 | `machines.suggest_name/rename` | `machines.suggestName/rename` | 建机建议是同步本地调用，沿用 Web 词表和 base36 后缀，无网络请求。重命名使用当前机器 revision 和 generation，返回 Operation。 |
| 等待当前开机可执行命令或连接 SSH | `machines.wait_exec_ready/wait_ssh_ready` | `machines.waitExecReady/waitSSHReady` | 平台验证当前这次开机的 Exec 或 SSH 就绪后返回机器视图。需要发命令时先等 Exec，需要 SSH 时单独等 SSH。 |
| 等待机器能力 | `machines.wait_capability` | `machines.waitCapability` | 平台在当前绑定上确认指定能力后返回。System 冷停机可等待 `lifecycle.stop`，再用返回的 revision 和 generation 发起停机。 |
| System 模板的启动路由 | `machines.system_placement` | `machines.systemPlacement` | 查询平台公布的 `boot.system` 能力，返回可传入建机的字段。本地使用发现到的运行时 ID，远端 Worker 交给平台自动安置。 |
| 到期、空闲和出站活动计数 | `machines.set_delete_after/set_auto_suspend_timeout/set_auto_hibernate_timeout/set_idle_ignore_outbound` | `machines.setDeleteAfter/setAutoSuspendTimeout/setAutoHibernateTimeout/setIdleIgnoreOutbound` | 以 Spec 和生命周期策略为准。到期秒数与 UTC cron 二选一，0 清除。Standby 和 Hibernate 采用相应空闲动作，0 关闭对应计时。出站计数参与 idle 观察配置。CLI／Web 走同一设置和计划。 |
| Spec draft/created/current、plan/apply、YAML 和 Labels | `machines.spec.get/create/plan/apply/update/validate_yaml/export_yaml/retry_package/get_labels/update_labels/list_by_labels/list_page_by_labels` | Spec builder 与 `machines.spec.get/create/plan/apply/update/validateYAML/exportYAML/retryPackage/getLabels/updateLabels/listByLabels/listPageByLabels` | 可比较 expected revision/hash。Plan 无写入，apply 保留 live、重启、拒绝和子项。Label 查询支持相同筛选和分页。MCP `change_machine_spec` 对当前或指定版本条件写入。 |
| 登录入口和入站保护 | `ingress.get/set_ssh/set_bot_protection` | `ingress.get/configure`、`machines.setSSH/setBotProtection` | 使用 ingress revision。SSH 关闭时撤销流但保留端口。bot protection 仅作用默认入口，off 为默认。未配置验证器时 on／sleep_only 返回能力错误。 |
| TCP／UDP 公开原始端口 | `ports.list/publish/delete` | `ports.list/publish/remove` | 默认 TCP。创建省略 If-Match，修订和删除携带映射 revision。分开观察 listener 和 upstream，raw 连接不唤醒。 |
| 默认代理、命名 HTTP(S) 服务 | `proxies.get_default/set_default/list_named/get_named/create_named/update_named/delete_named` | `proxies.getDefault/setDefault/list/get/create/update/remove`，`services` | auto 为默认，可用 manual 指定端口与协议。命名走 Service 注册，变更保留 Operation 与真实连接／就绪状态。 |
| 单机自定义域名 | `domains.list/get/plan/confirm/delete` | `domains.list/plan/confirm/remove` | 预览 DNS 计划，显式确认后以同一 DNS／证书状态观察。删除取域名 revision。未配置 issuer 报能力错误。 |
| 私网、策略和 packet wake | `networks.list/get_machine/set_defaults/get_wake_rule/set_wake_rule/get_policy/set_policy` | `networks.list/getMachine/setDefaults/membership/replaceMembership`，保留 packet-wake 方法 | 组网和 ACL 配置来自安装。membership 使用独立 policy revision，区分 desired/applied/superseded，空列表清除。迁移时检查 Worker 能力与实际网络准备。 |
| Desktop／Computer Use | `computer.display/screenshot/apps/drop_target/action/receipt/sequence` 与 viewer `get/renew/resize/launch_app` | `computer.display/screenshot/apps/dropTarget/action/receipt/sequence/viewer/renewViewer/resizeViewer/launchViewerApp` | 动作校验 binding、execution、display 代际。可按动作后截图顺序组合，未知派发查原 action ID。图像适配处理 Claude/OpenAI 数据格式。viewer 应用可返回 environment revision。MCP 使用有界截图响应。浏览器用同源票据连接桌面，Python 和带令牌的 Node SDK 直接向配置的平台协商 RFB。 |

### 按标签查找和修改机器

列表由平台筛选，所有条件必须同时满足。`env=preview` 匹配标签值，`gpu` 只检查键是否存在，值可以为空。列表自动翻页，也可以用 `list_page`／`listPage` 传入同样的条件和游标逐页查询。修改标签时传入上次读取的标签 revision 或 hash。遇到 `REVISION_CONFLICT` 时重新读取，再决定是否提交这次修改。

```python
for machine in client.machines.list(labels=["env=preview", "gpu"]):
    print(machine["name"])

current = client.machines.get_labels(machine_id)
updated = client.machines.add_labels(machine_id, {"env": "preview"}, expected_revision=current["revision"])
client.machines.remove_labels(machine_id, ["obsolete"], expected_hash=updated["hash"])
```

```ts
for await (const machine of client.machines.list({ labels: ["env=preview", "gpu"] })) {
  console.log(machine.name)
}

const current = await client.machines.getLabels(machineId)
const updated = await client.machines.addLabels(machineId, { env: "preview" }, { expected_revision: current.revision })
await client.machines.removeLabels(machineId, ["obsolete"], { expected_hash: updated.hash })
```

## Session、Automation、文件、存储与迁移

| 方法或协议 | Python 同步／异步 | TypeScript Node／Browser | 参数、返回和适用性 |
| --- | --- | --- | --- |
| Session 创建、操作和分支 | `agents.list/harnesses/get/by_request/start/branch/send/request/turn/respond/interrupt/close` | `agents.list/harnesses/get/byRequest/start/branch/send/request/turn/respond/interrupt/close` | harness 能力来自当前机，分支引自原受管 Fork Operation、ready child 和捕获 session。被动开关或原始 Fork 无法提供会话边界。 |
| Session 事件、等待和运行索引 | `agents.event_page/events/wait/run/runs` | `agents.eventPage/events/wait/run/runs` | 默认从 seq 0 开始，按 seq 续读去重。gap 后回到指定边界。便捷运行保留用户消息、回执和 turn，等待取消不会提交远端 interrupt。MCP 读取有界事件页。 |
| Automation run、查原请求与日志 | `automations.start/by_request/get_run/wait_run/run_logs` | `automations.start/byRequest/getRun/waitRun/runLogs` | 默认以 intent key 作 request ID。HTTP 202 返回 Run 和原 Operation ID。日志默认 stdout／offset 0／64 KiB，取 next 并检查 gap，可绑定 generation 与 Task ID。等待取消结束本地观察。 |
| Automation job、交付、描述与生命周期 | `automations.list/get/deliveries/logs/description/description_summaries/rename/restart/stop/delete` | `automations.list/listPage/get/deliveries/jobLogs/description/descriptions/rename/restart/stop/remove` | Job 信息包含当前 generation。重启、停止、删除遵循原 Operation。描述由正式路由返回当前生成状态。MCP 可查 job/run、读日志与提交生命周期动作。 |
| File v2 元数据与目录 | `fs.capabilities/list/stat/exists/realpath/mkdir/remove/copy/rename`，`files.v2` | `fs.capabilities/list/stat/exists/realpath/mkdir/remove/copy/rename`，`files.v2` | 路径支持 UTF-8 或字节路径，同参二选一。默认目录页 100，stat 默认跟随符号链接。递归和覆盖显式选择，响应保留逐项失败和原 transfer。 |
| File v2 读写、归档、传输 | `fs.read/archive/write/upload_archive/transfer/cancel` | `fs.read/download/archive/write/upload/uploadArchive/transfer/cancel` | 读取流支持 offset/length。写入固定大小、摘要、条件和原 upload/transfer ID，Node/Browser 的 Blob、流或本机文件路径按入口启用。MCP 使用有界读写和 transfer 查询，Browser 无本机文件路径。 |
| 固定保存视图 | `fs.list/stat/exists/realpath/read/archive` 的 `view="saved"` | 相同 `fs` 方法的 `view: "saved"` | 首次选择固定捕获，分页／跟进使用原 view ID，返回 source/read_only/captured_at/scope。读取不唤醒，写返回 FILE_READ_ONLY。无已发布 reader 返回相应能力错误。 |
| Snapshot 生命周期、版本与传输 | `snapshots.list/get/capture/checkpoint/restore/delete/verify/versions/create/set_current_version/restore_version/archive/unarchive/transfer` | `snapshots.list/get/create/delete/versions/setCurrentVersion/restore/archive/unarchive/transfer`，原 `capture/checkpoint/restore/rollbackVM` | 版本固定 ID，提升 current 受 revision CAS。Stage 不改 current，归档状态以验证后发布为准。删除校验引用，失败返回真实状态。 |
| 托管 Automation Snapshot／恢复 | `snapshots.create(..., managed_automations=True)`、`snapshots.restore_version` | `snapshots.create(..., {managedAutomations: true})`、`snapshots.restore` | 仅 VM capture 支持。固定版本可要求该策略，返回 capture/paused job 数量和原 Operation。恢复 Job paused，显式重启打开新 generation。MCP 三项固定版本工具同一合同。 |
| Volume、盘快照和挂载 | `volumes.list/get/create/grow/delete/list_snapshots/get_snapshot/create_snapshot/delete_snapshot/clone_snapshot/list_attachments/attach/detach` | `disks` 与旧 Volume 方法 | 保留多盘、绑定代际、唯一写者和相应 Operation。现有 CLI／Web 按部署权限。 |
| 安装级备份和单机备份 | `backups.list/get/list_policies/run`，`machine_backups.list/get/schedule_get/schedule_set/schedule_clear/trigger/delete/restore` | 安装级原方法，`machineBackups.list/get/scheduleGet/scheduleSet/scheduleClear/trigger/delete/restore` | 计划初始关闭， interval 或 UTC cron 恰选一个，带 retention 秒数。触发默认 StatePoint，disk 与 StatePoint 分开，恢复要求 confirm。M12 磁盘备份固定停机 System 机的真实盘集合，恢复按原 Operation 冷启并验证 `disk_writers`。旧 Worker 按能力报告拒绝。MCP 可列单机备份，保留 CLI／Web 入口。 |
| Bucket status 和配置 | `machine_storage.get/configure` | `machineStorage.get/configure` | Status 原样暴露 bucket_supported、backend、durability、unsynced、attempt 及 closure。已确认的 `remote_ref` 包含 closure、Bundle、reader 和全组代际。配置返回原 Operation，断线后查询原 attempt。平台分别报告已记录的远端点和未知的当前状态。M12 已在本机隔离 S3 验证在线写回与磁盘恢复，发布取决于 Main 后端注册和 M14 制品。 |
| 跨 Worker 迁移 | `migrations.start/get/cancel/reconcile` | `migrations.start/get/cancel/reconcile` | 默认 cold，live 要求兼容且受支持的源 backend。POST 按原 revision/intent 接受。持久 journal 使用原 Operation ID，区分 owner decision、connections 和失败效果。配置 Boot 环境的冷迁在目标 Guest 确认应用后返回可选的 `boot_environment`，包含 `revision` 与目标 `execution`。MCP `migrate_machine/get_machine_migration`。 |

Python Guest 与 Node Guest 的可用性受 grant 动作和实际 Guest relay 约束。浏览器 SDK 走浏览器管理身份，平台 MCP 走 CLI 管理身份。入口写入后遇断线，使用同一意图与原 operation、request、execution 或 transfer ID 对账。安装和生产能力在 M07、M12、M13、M14 的证据中独立记录。Windows RDP，组织、团队、计费、egress 控制与 sharing 不在本轮范围。现有 Browser SDK 管理入口继续提供，浏览器专项产品和移动产品暂缓。
